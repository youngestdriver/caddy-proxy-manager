package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed static
var staticFS embed.FS

type Entry struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Group         string   `json:"group"`
	Hosts         []string `json:"hosts"`
	Scheme        string   `json:"scheme"`
	Upstream      string   `json:"upstream"`
	SkipVerify    bool     `json:"skip_verify"`
	DialTimeout           string   `json:"dial_timeout,omitempty"`
	ResponseHeaderTimeout string   `json:"response_header_timeout,omitempty"`
	ReadTimeout           string   `json:"read_timeout"`
	WriteTimeout  string   `json:"write_timeout"`
	UpstreamHost  string   `json:"upstream_host,omitempty"`
	FlushInterval string   `json:"flush_interval,omitempty"`
	LBPolicy      string   `json:"lb_policy,omitempty"`
	LBTryDuration string   `json:"lb_try_duration,omitempty"`
	LBTryInterval string   `json:"lb_try_interval,omitempty"`
	FailDuration  string   `json:"fail_duration,omitempty"`
	MaxFails      int      `json:"max_fails,omitempty"`
	Extra         string   `json:"extra"`
	Enabled       bool     `json:"enabled"`
	System        bool     `json:"system"`
}

type ApplyResult struct {
	At  string `json:"at"`
	Ok  bool   `json:"ok"`
	Err string `json:"err"`
}

type Store struct {
	Global    string      `json:"global"`
	SiteHosts  string      `json:"site_hosts"`
	TLSBlock   string      `json:"tls_block"`
	Suffixes   []string    `json:"suffixes,omitempty"`
	ExtraSites string      `json:"extra_sites,omitempty"`
	Entries    []Entry     `json:"entries"`
	Secret    string      `json:"secret"`
	FileHash  string      `json:"file_hash"`
	LastApply ApplyResult `json:"last_apply"`
}

type Panel struct {
	mu       sync.Mutex
	dir      string
	adminURL string
	password string
	store    Store
}

type Upstream struct {
	Address     string `json:"address"`
	NumRequests int    `json:"num_requests"`
	Fails       int    `json:"fails"`
}

var idRe = regexp.MustCompile(`[^a-zA-Z0-9_]`)

func slug(s string) string {
	s = idRe.ReplaceAllString(strings.ToLower(s), "")
	if s == "" {
		s = "site"
	}
	return s
}

func (p *Panel) caddyfilePath() string { return filepath.Join(p.dir, "Caddyfile") }
func (p *Panel) storePath() string     { return filepath.Join(p.dir, "panel.json") }

func hashText(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func (p *Panel) loadStore() error {
	data, err := os.ReadFile(p.storePath())
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &p.store); err != nil {
		return err
	}
	p.store.normalize()
	return nil
}

// normalize repairs entries that lost their identifier.
func (s *Store) normalize() {
	used := map[string]bool{}
	for _, e := range s.Entries {
		if e.ID != "" {
			used[e.ID] = true
		}
	}
	for i := range s.Entries {
		if s.Entries[i].ID != "" {
			continue
		}
		base := slug(s.Entries[i].Name)
		id := base
		for n := 2; used[id]; n++ {
			id = fmt.Sprintf("%s%d", base, n)
		}
		s.Entries[i].ID = id
		used[id] = true
	}
}

func (p *Panel) saveStoreLocked() error {
	if p.store.Secret == "" {
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			return err
		}
		p.store.Secret = hex.EncodeToString(buf)
	}
	data, err := json.MarshalIndent(&p.store, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(p.storePath(), data)
}

func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ---------- Caddy admin API ----------

func (p *Panel) adminPost(path, body string, timeout time.Duration) error {
	req, err := http.NewRequest(http.MethodPost, p.adminURL+path, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "text/caddyfile")
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("无法连接 Caddy admin API: %v", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s", extractError(data, resp.StatusCode))
	}
	return nil
}

// adminJSON calls the Caddy admin API and decodes a JSON object response.
func (p *Panel) adminJSON(method, path, body string, timeout time.Duration) (map[string]interface{}, error) {
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, p.adminURL+path, rdr)
	if err != nil {
		return nil, err
	}
	if body != "" {
		req.Header.Set("Content-Type", "text/caddyfile")
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode >= 300 {
		return nil, errors.New(extractError(data, resp.StatusCode))
	}
	var out map[string]interface{}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func extractError(data []byte, code int) string {
	var payload struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(data, &payload) == nil && payload.Error != "" {
		return payload.Error
	}
	s := strings.TrimSpace(string(data))
	if s == "" {
		return fmt.Sprintf("Caddy 返回 HTTP %d", code)
	}
	return s
}

func (p *Panel) fetchUpstreams() []Upstream {
	ups := []Upstream{}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(p.adminURL + "/reverse_proxy/upstreams")
	if err != nil {
		return ups
	}
	defer resp.Body.Close()
	json.NewDecoder(resp.Body).Decode(&ups)
	return ups
}

// ---------- render ----------

func indentLines(s string, n int) string {
	prefix := strings.Repeat("\t", n)
	lines := strings.Split(strings.Trim(s, "\n"), "\n")
	for i, l := range lines {
		if strings.TrimSpace(l) == "" {
			lines[i] = ""
			continue
		}
		lines[i] = prefix + strings.TrimLeft(l, " \t")
	}
	return strings.Join(lines, "\n")
}

// indentFirst only shifts the opening line; nested lines keep their own indentation.
func indentFirst(s string, n int) string {
	lines := strings.Split(strings.Trim(s, "\n"), "\n")
	if len(lines) > 0 {
		lines[0] = strings.Repeat("\t", n) + strings.TrimLeft(lines[0], " \t")
	}
	return strings.Join(lines, "\n")
}

// indentBlock shifts the opening and closing lines; body lines keep their indentation.
func indentBlock(s string, n int) string {
	prefix := strings.Repeat("\t", n)
	lines := strings.Split(strings.Trim(s, "\n"), "\n")
	if len(lines) == 0 {
		return s
	}
	lines[0] = prefix + strings.TrimLeft(lines[0], " \t")
	if len(lines) > 1 {
		last := len(lines) - 1
		lines[last] = prefix + strings.TrimLeft(lines[last], " \t")
	}
	return strings.Join(lines, "\n")
}

func leadingWhitespace(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] != ' ' && s[i] != '\t' {
			return s[:i]
		}
	}
	return s
}

// indentExtra strips common leading whitespace across non-empty lines and
// indents each non-empty line by n tabs so nested blocks keep relative indent.
func indentExtra(s string, n int) string {
	prefix := strings.Repeat("\t", n)
	lines := strings.Split(strings.Trim(s, "\n"), "\n")
	common := ""
	first := true
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		ws := leadingWhitespace(l)
		if first {
			common = ws
			first = false
			continue
		}
		limit := len(common)
		if len(ws) < limit {
			limit = len(ws)
		}
		j := 0
		for j < limit && common[j] == ws[j] {
			j++
		}
		common = common[:j]
	}
	for i, l := range lines {
		if strings.TrimSpace(l) == "" {
			lines[i] = ""
			continue
		}
		lines[i] = prefix + strings.TrimPrefix(l, common)
	}
	return strings.Join(lines, "\n")
}

func formatUpstreamTargets(upstream, scheme string) string {
	fields := strings.Fields(upstream)
	if scheme == "https" {
		for i, f := range fields {
			if !strings.HasPrefix(f, "https://") && !strings.HasPrefix(f, "http://") {
				fields[i] = "https://" + f
			}
		}
	}
	return strings.Join(fields, " ")
}

func render(s *Store) string {
	var b strings.Builder
	g := strings.TrimSpace(s.Global)
	if g != "" {
		if !strings.HasPrefix(g, "{") {
			g = "{\n" + indentLines(g, 1) + "\n}"
		}
		b.WriteString(g)
		b.WriteString("\n\n")
	}
	if strings.TrimSpace(s.SiteHosts) != "" {
		b.WriteString(strings.TrimSpace(s.SiteHosts))
		b.WriteString(" {\n")
	}
	if strings.TrimSpace(s.TLSBlock) != "" {
		b.WriteString(indentBlock(s.TLSBlock, 1))
		b.WriteString("\n")
	}
	for _, e := range s.Entries {
		hasUpstream := strings.TrimSpace(e.Upstream) != ""
		hasExtra := strings.TrimSpace(e.Extra) != ""
		if !e.Enabled || len(e.Hosts) == 0 || (!hasUpstream && !hasExtra) {
			continue
		}
		target := ""
		if hasUpstream {
			target = formatUpstreamTargets(e.Upstream, e.Scheme)
			if target == "" && !hasExtra {
				continue
			}
		}
		b.WriteString("\n")
		if e.Name != "" {
			b.WriteString("\t# " + strings.ReplaceAll(e.Name, "\n", " ") + "\n")
		}
		fmt.Fprintf(&b, "\t@%s host %s\n", e.ID, strings.Join(e.Hosts, " "))
		fmt.Fprintf(&b, "\thandle @%s {\n", e.ID)
		if target != "" {
			fmt.Fprintf(&b, "\t\treverse_proxy %s {\n", target)
			// Without this, a reload sends a websocket close frame to every
			// proxied connection and waits for the write. A half-dead client
			// makes that write block for minutes, and Caddy holds its config
			// lock the whole time, so /load never answers.
			b.WriteString("\t\t\tstream_close_delay 1s\n")
			if e.FlushInterval != "" {
				fmt.Fprintf(&b, "\t\t\tflush_interval %s\n", e.FlushInterval)
			}
			if e.UpstreamHost != "" {
				fmt.Fprintf(&b, "\t\t\theader_up Host %s\n", e.UpstreamHost)
			}
			if e.LBPolicy != "" {
				fmt.Fprintf(&b, "\t\t\tlb_policy %s\n", e.LBPolicy)
			}
			if e.LBTryDuration != "" {
				fmt.Fprintf(&b, "\t\t\tlb_try_duration %s\n", e.LBTryDuration)
			}
			if e.LBTryInterval != "" {
				fmt.Fprintf(&b, "\t\t\tlb_try_interval %s\n", e.LBTryInterval)
			}
			if e.FailDuration != "" {
				fmt.Fprintf(&b, "\t\t\tfail_duration %s\n", e.FailDuration)
			}
			if e.MaxFails > 0 {
				fmt.Fprintf(&b, "\t\t\tmax_fails %d\n", e.MaxFails)
			}
			needTLSServerName := e.Scheme == "https" && e.UpstreamHost != ""
			if e.SkipVerify || e.DialTimeout != "" || e.ResponseHeaderTimeout != "" || e.ReadTimeout != "" || e.WriteTimeout != "" || needTLSServerName {
				b.WriteString("\t\t\ttransport http {\n")
				if e.DialTimeout != "" {
					fmt.Fprintf(&b, "\t\t\t\tdial_timeout %s\n", e.DialTimeout)
				}
				if e.ResponseHeaderTimeout != "" {
					fmt.Fprintf(&b, "\t\t\t\tresponse_header_timeout %s\n", e.ResponseHeaderTimeout)
				}
				if e.ReadTimeout != "" {
					fmt.Fprintf(&b, "\t\t\t\tread_timeout %s\n", e.ReadTimeout)
				}
				if e.WriteTimeout != "" {
					fmt.Fprintf(&b, "\t\t\t\twrite_timeout %s\n", e.WriteTimeout)
				}
				if needTLSServerName {
					fmt.Fprintf(&b, "\t\t\t\ttls_server_name %s\n", e.UpstreamHost)
				}
				if e.SkipVerify {
					b.WriteString("\t\t\t\ttls_insecure_skip_verify\n")
				}
				b.WriteString("\t\t\t}\n")
			}
			b.WriteString("\t\t}\n")
		}
		if hasExtra {
			b.WriteString(indentExtra(e.Extra, 2))
			b.WriteString("\n")
		}
		b.WriteString("\t}\n")
	}
	b.WriteString("\n\thandle {\n\t\trespond 404\n\t}\n}\n")
	if strings.TrimSpace(s.ExtraSites) != "" {
		b.WriteString("\n")
		b.WriteString(strings.Trim(s.ExtraSites, "\r\n"))
		b.WriteString("\n")
	}
	return b.String()
}

// ---------- parser ----------

// readBlock reads a block whose opening brace is the last character of lines[start].
func readBlock(lines []string, start int) (header string, body []string, next int, err error) {
	t := strings.TrimSpace(lines[start])
	if !strings.HasSuffix(t, "{") {
		return "", nil, start, errors.New("block opener expected")
	}
	header = strings.TrimSpace(strings.TrimSuffix(t, "{"))
	depth := 0
	for i := start; i < len(lines); i++ {
		depth += strings.Count(lines[i], "{") - strings.Count(lines[i], "}")
		if i == start {
			if depth < 1 {
				return "", nil, start, errors.New("bad block")
			}
			continue
		}
		if depth <= 0 {
			if idx := strings.LastIndex(lines[i], "}"); idx >= 0 {
				before := strings.TrimSpace(lines[i][:idx])
				if before != "" {
					body = append(body, before)
				}
			}
			return header, body, i + 1, nil
		}
		body = append(body, lines[i])
	}
	return "", nil, start, errors.New("unclosed block")
}

func cleanBlock(header string, body []string) string {
	var b strings.Builder
	b.WriteString(header)
	b.WriteString(" {\n")
	for _, l := range body {
		b.WriteString(l)
		b.WriteString("\n")
	}
	b.WriteString("}")
	return b.String()
}

func parseTransportHTTP(body []string, e *Entry) {
	for _, l := range body {
		lt := strings.TrimSpace(l)
		if lt == "" || strings.HasPrefix(lt, "#") {
			continue
		}
		fields := strings.Fields(lt)
		if len(fields) == 0 {
			continue
		}
		val := ""
		if len(fields) > 1 {
			val = strings.Join(fields[1:], " ")
		}
		switch fields[0] {
		case "tls_insecure_skip_verify":
			e.SkipVerify = true
		case "dial_timeout":
			e.DialTimeout = val
		case "response_header_timeout":
			e.ResponseHeaderTimeout = val
		case "read_timeout":
			e.ReadTimeout = val
		case "write_timeout":
			e.WriteTimeout = val
		case "tls_server_name":
			if e.UpstreamHost == "" {
				e.UpstreamHost = val
			}
		}
	}
}

func parseProxyBody(body []string, e *Entry) {
	for i := 0; i < len(body); i++ {
		t := strings.TrimSpace(body[i])
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if t == "transport http {" || strings.HasPrefix(t, "transport http ") {
			_, tb, next, err := readBlock(body, i)
			if err == nil {
				parseTransportHTTP(tb, e)
				i = next - 1
			}
			continue
		}
		if strings.HasSuffix(t, "{") {
			if _, _, next, err := readBlock(body, i); err == nil {
				i = next - 1
			}
			continue
		}
		fields := strings.Fields(t)
		if len(fields) < 2 {
			continue
		}
		val := strings.Join(fields[1:], " ")
		switch fields[0] {
		case "flush_interval":
			e.FlushInterval = val
		case "header_up":
			if len(fields) >= 3 && strings.EqualFold(fields[1], "Host") {
				e.UpstreamHost = strings.Join(fields[2:], " ")
			}
		case "lb_policy":
			e.LBPolicy = val
		case "lb_try_duration":
			e.LBTryDuration = val
		case "lb_try_interval":
			e.LBTryInterval = val
		case "fail_duration":
			e.FailDuration = val
		case "max_fails":
			if n, err := strconv.Atoi(fields[1]); err == nil && n > 0 {
				e.MaxFails = n
			}
		}
	}
}

func parseReverseProxyTargets(target string, scheme *string) string {
	fields := strings.Fields(target)
	for i, f := range fields {
		switch {
		case strings.HasPrefix(f, "https://"):
			*scheme = "https"
			fields[i] = strings.TrimPrefix(f, "https://")
		case strings.HasPrefix(f, "http://"):
			*scheme = "http"
			fields[i] = strings.TrimPrefix(f, "http://")
		}
	}
	return strings.Join(fields, " ")
}

func parseHandle(id string, hosts []string, body []string) Entry {
	e := Entry{ID: id, Hosts: hosts, Scheme: "http", Enabled: true}
	var extra []string
	for i := 0; i < len(body); i++ {
		t := strings.TrimSpace(body[i])
		if strings.HasPrefix(t, "reverse_proxy") {
			target := strings.TrimSpace(strings.TrimPrefix(t, "reverse_proxy"))
			if strings.HasSuffix(target, "{") {
				target = strings.TrimSpace(strings.TrimSuffix(target, "{"))
				if _, rb, next, err := readBlock(body, i); err == nil {
					parseProxyBody(rb, &e)
					i = next - 1
				}
			}
			e.Upstream = parseReverseProxyTargets(target, &e.Scheme)
			continue
		}
		if strings.HasSuffix(t, "{") {
			if header, nb, next, err := readBlock(body, i); err == nil {
				ws := leadingWhitespace(body[i])
				dedented := make([]string, len(nb))
				for idx, line := range nb {
					dedented[idx] = strings.TrimPrefix(line, ws)
				}
				extra = append(extra, cleanBlock(header, dedented))
				i = next - 1
				continue
			}
		}
		if t != "" && !strings.HasPrefix(t, "#") {
			extra = append(extra, strings.TrimLeft(body[i], " \t"))
		}
	}
	e.Extra = strings.Join(extra, "\n")
	e.System = id == "manage"
	return e
}

func nameFromHost(host string) string {
	if i := strings.Index(host, "."); i > 0 {
		return host[:i]
	}
	return host
}

func parseSiteBody(body []string, s *Store) {
	var comment string
	for i := 0; i < len(body); {
		t := strings.TrimSpace(body[i])
		if t == "" {
			i++
			continue
		}
		if strings.HasPrefix(t, "#") {
			comment = strings.TrimSpace(strings.TrimPrefix(t, "#"))
			i++
			continue
		}
		if strings.HasPrefix(t, "tls") && strings.HasSuffix(t, "{") {
			if header, tb, next, err := readBlock(body, i); err == nil {
				s.TLSBlock = cleanBlock(header, tb)
				i = next
				comment = ""
				continue
			}
		}
		if strings.HasPrefix(t, "@") && strings.Contains(t, " host ") {
			fields := strings.Fields(t)
			if len(fields) >= 3 && fields[1] == "host" {
				name := strings.TrimPrefix(fields[0], "@")
				hosts := fields[2:]
				if i+1 < len(body) {
					nt := strings.TrimSpace(body[i+1])
					if strings.HasPrefix(nt, "handle @"+name) && strings.HasSuffix(nt, "{") {
						if _, hb, next, err := readBlock(body, i+1); err == nil {
							e := parseHandle(name, hosts, hb)
							if comment != "" {
								e.Name = comment
							} else {
								e.Name = nameFromHost(hosts[0])
							}
							s.Entries = append(s.Entries, e)
							i = next
							comment = ""
							continue
						}
					}
				}
			}
		}
		i++
	}
}

func parseCaddyfile(text string) (*Store, error) {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	s := &Store{}
	i := 0
	for i < len(lines) && strings.TrimSpace(lines[i]) == "" {
		i++
	}
	if i < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i]), "{") {
		if header, body, next, err := readBlock(lines, i); err == nil {
			s.Global = cleanBlock(header, body)
			i = next
		}
	}
	for i < len(lines) {
		t := strings.TrimSpace(lines[i])
		if t == "" || strings.HasPrefix(t, "#") {
			i++
			continue
		}
		if strings.HasSuffix(t, "{") {
			header := strings.TrimSpace(strings.TrimSuffix(t, "{"))
			_, body, next, err := readBlock(lines, i)
			if err != nil {
				return nil, err
			}
			s.SiteHosts = header
			parseSiteBody(body, s)
			i = next
			break
		}
		i++
	}
	if s.SiteHosts == "" {
		return nil, errors.New("没有找到站点块")
	}
	if len(s.Entries) == 0 {
		return nil, errors.New("没有解析出任何反代条目")
	}
	if i < len(lines) {
		rest := strings.Trim(strings.Join(lines[i:], "\n"), "\n")
		if strings.TrimSpace(rest) != "" {
			s.ExtraSites = rest
		}
	}
	return s, nil
}

// ---------- HTTP handlers ----------

func (p *Panel) sign(exp int64) string {
	mac := hmac.New(sha256.New, []byte(p.store.Secret))
	fmt.Fprintf(mac, "%d", exp)
	return fmt.Sprintf("%d.%s", exp, hex.EncodeToString(mac.Sum(nil)))
}

func (p *Panel) validCookie(r *http.Request) bool {
	c, err := r.Cookie("panel_token")
	if err != nil {
		return false
	}
	parts := strings.SplitN(c.Value, ".", 2)
	if len(parts) != 2 {
		return false
	}
	exp, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return false
	}
	expect := p.sign(exp)
	return subtle.ConstantTimeCompare([]byte(expect), []byte(c.Value)) == 1
}

func (p *Panel) writeJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func (p *Panel) writeErr(w http.ResponseWriter, code int, msg string) {
	p.writeJSON(w, code, map[string]string{"error": msg})
}

func (p *Panel) apiLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		p.writeErr(w, 400, "请求格式错误")
		return
	}
	if p.password == "" || subtle.ConstantTimeCompare([]byte(body.Password), []byte(p.password)) != 1 {
		time.Sleep(400 * time.Millisecond)
		p.writeErr(w, 401, "口令错误")
		return
	}
	exp := time.Now().Add(7 * 24 * time.Hour).Unix()
	http.SetCookie(w, &http.Cookie{
		Name:     "panel_token",
		Value:    p.sign(exp),
		Path:     "/",
		Expires:  time.Unix(exp, 0),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.Header.Get("X-Forwarded-Proto") == "https",
	})
	p.writeJSON(w, 200, map[string]bool{"ok": true})
}

func (p *Panel) apiLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: "panel_token", Value: "", Path: "/", MaxAge: -1})
	p.writeJSON(w, 200, map[string]bool{"ok": true})
}

func (p *Panel) apiState(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	s := p.store
	p.mu.Unlock()

	drift := false
	if data, err := os.ReadFile(p.caddyfilePath()); err == nil {
		drift = s.FileHash != "" && hashText(string(data)) != s.FileHash
	}
	type state struct {
		Entries   []Entry     `json:"entries"`
		Upstreams []Upstream  `json:"upstreams"`
		Drift     bool        `json:"drift"`
		Version   string      `json:"version"`
		SiteHosts string      `json:"site_hosts"`
		Suffixes  []string    `json:"suffixes"`
		Global    string      `json:"global"`
		LastApply ApplyResult `json:"last_apply"`
	}
	p.writeJSON(w, 200, state{
		Entries:   s.Entries,
		Upstreams: p.fetchUpstreams(),
		Drift:     drift,
		Version:   os.Getenv("CADDY_VERSION"),
		SiteHosts: s.SiteHosts,
		Suffixes:  s.Suffixes,
		Global:    s.Global,
		LastApply: s.LastApply,
	})
}

// apiSaveSettings stores panel-only settings. Nothing here reaches Caddy, so
// no reload is triggered.
func (p *Panel) apiSaveSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Suffixes []string `json:"suffixes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		p.writeErr(w, 400, "请求格式错误")
		return
	}
	var out []string
	seen := map[string]bool{}
	for _, s := range body.Suffixes {
		s = strings.ToLower(strings.Trim(strings.TrimSpace(s), "."))
		if s == "" || strings.ContainsAny(s, " \t/") || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	p.mu.Lock()
	p.store.Suffixes = out
	err := p.saveStoreLocked()
	p.mu.Unlock()
	if err != nil {
		p.writeErr(w, 500, "保存失败: "+err.Error())
		return
	}
	p.writeJSON(w, 200, map[string]interface{}{"ok": true, "suffixes": out})
}

func (p *Panel) applyLocked() error {
	text := render(&p.store)
	if err := p.adminPost("/adapt", text, 20*time.Second); err != nil {
		p.store.LastApply = ApplyResult{At: time.Now().Format(time.RFC3339), Ok: false, Err: err.Error()}
		p.saveStoreLocked()
		return err
	}
	// A /load that never answers usually means Caddy applied the config but
	// stalled shutting down the old one, so trust the running config over the
	// HTTP response before rolling anything back.
	if loadErr := p.adminPost("/load", text, 30*time.Second); loadErr != nil && !p.waitRunningMatches(text, 2*time.Minute) {
		if retryErr := p.adminPost("/load", text, 30*time.Second); retryErr != nil && !p.waitRunningMatches(text, 30*time.Second) {
			p.store.LastApply = ApplyResult{At: time.Now().Format(time.RFC3339), Ok: false, Err: loadErr.Error()}
			p.saveStoreLocked()
			return loadErr
		}
	}
	if data, err := os.ReadFile(p.caddyfilePath()); err == nil {
		backup := fmt.Sprintf("%s.bak-%s", p.caddyfilePath(), time.Now().Format("20060102-150405"))
		os.WriteFile(backup, data, 0o644)
	}
	if err := writeFileAtomic(p.caddyfilePath(), []byte(text)); err != nil {
		return fmt.Errorf("配置已生效，但写回文件失败: %v", err)
	}
	p.store.FileHash = hashText(text)
	p.store.LastApply = ApplyResult{At: time.Now().Format(time.RFC3339), Ok: true}
	p.saveStoreLocked()
	return nil
}

// waitRunningMatches polls until Caddy's running config equals the one the
// given Caddyfile adapts to. A GET on /config/ blocks while a load is in
// flight, so each attempt is bounded and the whole wait is capped by timeout.
func (p *Panel) waitRunningMatches(text string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if p.runningMatches(text) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(3 * time.Second)
	}
}

func (p *Panel) runningMatches(text string) bool {
	adapted, err := p.adminJSON(http.MethodPost, "/adapt", text, 15*time.Second)
	if err != nil {
		return false
	}
	want, ok := adapted["result"]
	if !ok {
		return false
	}
	running, err := p.adminJSON(http.MethodGet, "/config/", "", 15*time.Second)
	if err != nil {
		return false
	}
	return reflect.DeepEqual(want, running)
}

// saveConfigLocked writes the rendered Caddyfile without reloading Caddy.
// Used for panel-only changes such as entry ordering, where the order in
// the running config has no effect on request handling.
func (p *Panel) saveConfigLocked() error {
	text := render(&p.store)
	if err := writeFileAtomic(p.caddyfilePath(), []byte(text)); err != nil {
		return err
	}
	p.store.FileHash = hashText(text)
	return p.saveStoreLocked()
}

func cleanEntry(e *Entry) {
	e.Hosts = cleanHosts(e.Hosts)
	if e.Scheme == "" {
		e.Scheme = "http"
	}
	e.Upstream = strings.Join(strings.Fields(e.Upstream), " ")
	e.DialTimeout = strings.TrimSpace(e.DialTimeout)
	e.ResponseHeaderTimeout = strings.TrimSpace(e.ResponseHeaderTimeout)
	e.ReadTimeout = strings.TrimSpace(e.ReadTimeout)
	e.WriteTimeout = strings.TrimSpace(e.WriteTimeout)
	e.UpstreamHost = strings.TrimSpace(e.UpstreamHost)
	e.FlushInterval = strings.TrimSpace(e.FlushInterval)
	e.LBPolicy = strings.TrimSpace(e.LBPolicy)
	e.LBTryDuration = strings.TrimSpace(e.LBTryDuration)
	e.LBTryInterval = strings.TrimSpace(e.LBTryInterval)
	e.FailDuration = strings.TrimSpace(e.FailDuration)
	if e.MaxFails < 0 {
		e.MaxFails = 0
	}
}

func (p *Panel) apiCreateEntry(w http.ResponseWriter, r *http.Request) {
	var e Entry
	if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
		p.writeErr(w, 400, "请求格式错误")
		return
	}
	cleanEntry(&e)
	if e.Name == "" && len(e.Hosts) > 0 {
		e.Name = nameFromHost(e.Hosts[0])
	}
	if e.ID == "" {
		e.ID = slug(e.Name)
	}
	if len(e.Hosts) == 0 || (e.Upstream == "" && strings.TrimSpace(e.Extra) == "") {
		p.writeErr(w, 400, "域名和上游/自定义指令不能同时为空")
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e.Hosts = p.expandHosts(e.Hosts)
	for _, x := range p.store.Entries {
		if x.ID == e.ID {
			p.writeErr(w, 400, "名称冲突，请换一个名称")
			return
		}
	}
	p.store.Entries = append(p.store.Entries, e)
	if err := p.applyLocked(); err != nil {
		p.store.Entries = p.store.Entries[:len(p.store.Entries)-1]
		p.saveStoreLocked()
		p.writeErr(w, 400, err.Error())
		return
	}
	p.writeJSON(w, 200, map[string]interface{}{"ok": true, "entry": e})
}

func findEntry(entries []Entry, id string) int {
	for i, e := range entries {
		if e.ID == id {
			return i
		}
	}
	return -1
}

func (p *Panel) apiUpdateEntry(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var e Entry
	if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
		p.writeErr(w, 400, "请求格式错误")
		return
	}
	cleanEntry(&e)
	e.ID = id
	p.mu.Lock()
	defer p.mu.Unlock()
	idx := findEntry(p.store.Entries, id)
	if idx < 0 {
		p.writeErr(w, 404, "条目不存在")
		return
	}
	if p.store.Entries[idx].System {
		e.System = true
	}
	if len(e.Hosts) == 0 || (e.Upstream == "" && strings.TrimSpace(e.Extra) == "") {
		p.writeErr(w, 400, "域名和上游/自定义指令不能同时为空")
		return
	}
	old := p.store.Entries[idx]
	e.Hosts = p.expandHosts(e.Hosts)
	p.store.Entries[idx] = e
	if err := p.applyLocked(); err != nil {
		p.store.Entries[idx] = old
		p.saveStoreLocked()
		p.writeErr(w, 400, err.Error())
		return
	}
	p.writeJSON(w, 200, map[string]interface{}{"ok": true, "entry": e})
}

func (p *Panel) apiDeleteEntry(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p.mu.Lock()
	defer p.mu.Unlock()
	idx := findEntry(p.store.Entries, id)
	if idx < 0 {
		p.writeErr(w, 404, "条目不存在")
		return
	}
	if p.store.Entries[idx].System {
		p.writeErr(w, 400, "系统条目不能删除")
		return
	}
	old := p.store.Entries
	entry := p.store.Entries[idx]
	p.store.Entries = append(append([]Entry{}, p.store.Entries[:idx]...), p.store.Entries[idx+1:]...)
	if err := p.applyLocked(); err != nil {
		p.store.Entries = old
		p.saveStoreLocked()
		p.writeErr(w, 400, err.Error())
		return
	}
	p.writeJSON(w, 200, map[string]interface{}{"ok": true, "deleted": entry.ID})
}

func (p *Panel) apiPreview(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	text := render(&p.store)
	p.mu.Unlock()
	p.writeJSON(w, 200, map[string]string{"caddyfile": text})
}

type upstreamCheckResult struct {
	Address string `json:"address"`
	Ok      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`
}

// apiCheckUpstream reports whether TCP connections to all configured upstreams
// can be established. It is a fast reachability hint, not a full HTTP check.
func (p *Panel) apiCheckUpstream(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Scheme   string `json:"scheme"`
		Upstream string `json:"upstream"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		p.writeErr(w, 400, "请求格式错误")
		return
	}
	addrs, err := upstreamAddrs(body.Upstream, body.Scheme)
	if err != nil {
		p.writeJSON(w, 200, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	results := make([]upstreamCheckResult, len(addrs))
	var wg sync.WaitGroup
	for i, addr := range addrs {
		wg.Add(1)
		go func(idx int, target string) {
			defer wg.Done()
			conn, err := net.DialTimeout("tcp", target, 2500*time.Millisecond)
			if err != nil {
				results[idx] = upstreamCheckResult{Address: target, Ok: false, Error: err.Error()}
				return
			}
			conn.Close()
			results[idx] = upstreamCheckResult{Address: target, Ok: true}
		}(i, addr)
	}
	wg.Wait()

	var errs []string
	for _, res := range results {
		if !res.Ok {
			errs = append(errs, fmt.Sprintf("%s: %s", res.Address, res.Error))
		}
	}
	if len(errs) > 0 {
		p.writeJSON(w, 200, map[string]interface{}{
			"ok":        false,
			"error":     strings.Join(errs, "\n"),
			"addresses": addrs,
			"results":   results,
		})
		return
	}
	p.writeJSON(w, 200, map[string]interface{}{
		"ok":        true,
		"address":   strings.Join(addrs, " "),
		"addresses": addrs,
		"results":   results,
	})
}

func upstreamAddrs(upstream, scheme string) ([]string, error) {
	fields := strings.Fields(upstream)
	if len(fields) == 0 {
		return nil, errors.New("上游地址为空")
	}
	addrs := make([]string, 0, len(fields))
	for _, f := range fields {
		addr, err := upstreamAddr(f, scheme)
		if err != nil {
			return nil, err
		}
		addrs = append(addrs, addr)
	}
	return addrs, nil
}

func upstreamAddr(upstream, scheme string) (string, error) {
	u := strings.TrimSpace(upstream)
	if u == "" {
		return "", errors.New("上游地址为空")
	}
	if strings.ContainsAny(u, " \t/") {
		return "", errors.New("地址里不要带路径或空格")
	}
	host, port, err := net.SplitHostPort(u)
	if err == nil {
		if host == "" || port == "" {
			return "", errors.New("地址格式应为 主机:端口")
		}
		return net.JoinHostPort(host, port), nil
	}
	if scheme == "https" {
		return net.JoinHostPort(u, "443"), nil
	}
	return net.JoinHostPort(u, "80"), nil
}

func (p *Panel) apiApply(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.applyLocked(); err != nil {
		p.writeErr(w, 400, err.Error())
		return
	}
	p.writeJSON(w, 200, map[string]interface{}{
		"ok":         true,
		"entries":    len(p.store.Entries),
		"last_apply": p.store.LastApply,
	})
}

func (p *Panel) apiImport(w http.ResponseWriter, r *http.Request) {
	data, err := os.ReadFile(p.caddyfilePath())
	if err != nil {
		p.writeErr(w, 500, "读取 Caddyfile 失败: "+err.Error())
		return
	}
	st, err := parseCaddyfile(string(data))
	if err != nil {
		p.writeErr(w, 400, "解析失败: "+err.Error())
		return
	}
	p.mu.Lock()
	st.Secret = p.store.Secret
	st.LastApply = p.store.LastApply
	old := p.store.Entries
	p.store = *st
	p.store.normalize()
	for i := range p.store.Entries {
		for _, e := range old {
			if e.ID == p.store.Entries[i].ID {
				p.store.Entries[i].Group = e.Group
				break
			}
		}
	}
	p.store.FileHash = hashText(string(data))
	err = p.saveStoreLocked()
	p.mu.Unlock()
	if err != nil {
		p.writeErr(w, 500, err.Error())
		return
	}
	p.writeJSON(w, 200, map[string]interface{}{"ok": true, "count": len(st.Entries)})
}

func (p *Panel) apiReorder(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		p.writeErr(w, 400, "请求格式错误")
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(body.IDs) != len(p.store.Entries) {
		p.writeErr(w, 400, "条目列表不匹配")
		return
	}
	byID := make(map[string]Entry, len(p.store.Entries))
	for _, e := range p.store.Entries {
		byID[e.ID] = e
	}
	out := make([]Entry, 0, len(body.IDs))
	seen := map[string]bool{}
	for _, id := range body.IDs {
		e, ok := byID[id]
		if !ok || seen[id] {
			p.writeErr(w, 400, "条目列表不匹配")
			return
		}
		seen[id] = true
		out = append(out, e)
	}
	old := p.store.Entries
	p.store.Entries = out
	if err := p.saveConfigLocked(); err != nil {
		p.store.Entries = old
		p.saveStoreLocked()
		p.writeErr(w, 500, err.Error())
		return
	}
	p.writeJSON(w, 200, map[string]bool{"ok": true})
}

func (p *Panel) apiDownload(w http.ResponseWriter, r *http.Request) {
	data, err := os.ReadFile(p.caddyfilePath())
	if err != nil {
		p.writeErr(w, 500, err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="Caddyfile"`)
	w.Write(data)
}

func cleanHosts(in []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, h := range in {
		for _, part := range strings.FieldsFunc(h, func(r rune) bool {
			return r == ',' || r == ' ' || r == '\n' || r == '\r' || r == '\t'
		}) {
			part = strings.TrimSpace(part)
			if part == "" || seen[part] {
				continue
			}
			seen[part] = true
			out = append(out, part)
		}
	}
	return out
}

// expandHosts turns a bare label into one host per configured suffix, so
// typing "abc" yields abc.<suffix> for every entry in settings. Anything
// containing a dot is taken literally. Callers must hold p.mu.
func (p *Panel) expandHosts(hosts []string) []string {
	if len(p.store.Suffixes) == 0 {
		return hosts
	}
	out := make([]string, 0, len(hosts))
	seen := map[string]bool{}
	add := func(h string) {
		if h == "" || seen[h] {
			return
		}
		seen[h] = true
		out = append(out, h)
	}
	for _, h := range hosts {
		if strings.Contains(h, ".") {
			add(h)
			continue
		}
		for _, suffix := range p.store.Suffixes {
			add(h + "." + suffix)
		}
	}
	return out
}

func main() {
	listen := flag.String("listen", "127.0.0.1:8081", "listen address")
	dir := flag.String("dir", "/etc/caddy", "directory containing Caddyfile")
	admin := flag.String("admin", "http://127.0.0.1:2019", "caddy admin api url")
	password := flag.String("password", "", "管理口令（也可用 PANEL_PASSWORD 环境变量）")
	flag.Parse()

	pw := *password
	if pw == "" {
		pw = os.Getenv("PANEL_PASSWORD")
	}
	p := &Panel{
		dir:      *dir,
		adminURL: strings.TrimRight(*admin, "/"),
		password: pw,
	}

	if err := p.loadStore(); err != nil {
		// first run: import the existing Caddyfile
		if data, ferr := os.ReadFile(p.caddyfilePath()); ferr == nil {
			st, perr := parseCaddyfile(string(data))
			if perr != nil {
				log.Printf("首次导入失败，面板不接管配置: %v", perr)
			} else {
				st.normalize()
				st.FileHash = hashText(string(data))
				p.store = *st
				if err := p.saveStoreLocked(); err != nil {
					log.Printf("写入 panel.json 失败: %v", err)
				}
				log.Printf("首次导入成功，共 %d 条", len(st.Entries))
			}
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/login", p.apiLogin)
	mux.HandleFunc("POST /api/logout", p.apiLogout)

	auth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !p.validCookie(r) {
				p.writeErr(w, 401, "未登录")
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("GET /api/state", auth(p.apiState))
	mux.HandleFunc("POST /api/entries", auth(p.apiCreateEntry))
	mux.HandleFunc("PUT /api/entries/{id}", auth(p.apiUpdateEntry))
	mux.HandleFunc("DELETE /api/entries/{id}", auth(p.apiDeleteEntry))
	mux.HandleFunc("GET /api/preview", auth(p.apiPreview))
	mux.HandleFunc("POST /api/check-upstream", auth(p.apiCheckUpstream))
	mux.HandleFunc("POST /api/import", auth(p.apiImport))
	mux.HandleFunc("POST /api/apply", auth(p.apiApply))
	mux.HandleFunc("PUT /api/settings", auth(p.apiSaveSettings))
	mux.HandleFunc("POST /api/reorder", auth(p.apiReorder))
	mux.HandleFunc("GET /api/caddyfile", auth(p.apiDownload))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	})

	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		log.Fatal(err)
	}
	fileServer := http.FileServer(http.FS(sub))
	mux.Handle("/static/", http.StripPrefix("/static/", fileServer))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		data, err := fs.ReadFile(sub, "index.html")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(data)
	})

	log.Printf("caddy-panel listening on %s, dir=%s, admin=%s", *listen, *dir, *admin)
	if err := http.ListenAndServe(*listen, mux); err != nil {
		log.Fatal(err)
	}
}
