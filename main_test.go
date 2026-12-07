package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestParseCurrentCaddyfile(t *testing.T) {
	data, err := os.ReadFile("testdata/Caddyfile")
	if err != nil {
		t.Fatal(err)
	}
	st, err := parseCaddyfile(string(data))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(st.Entries) < 20 {
		t.Fatalf("expected >=20 entries, got %d", len(st.Entries))
	}
	if st.SiteHosts == "" || st.Global == "" || st.TLSBlock == "" {
		t.Fatalf("missing global/site/tls: %q %q %q", st.Global, st.SiteHosts, st.TLSBlock)
	}

	byID := map[string]Entry{}
	for _, e := range st.Entries {
		byID[e.ID] = e
	}
	pve, ok := byID["pve"]
	if !ok {
		t.Fatal("pve entry missing")
	}
	if pve.Scheme != "https" || pve.Upstream != "192.0.2.10:8006" || !pve.SkipVerify {
		t.Fatalf("pve parsed wrong: %+v", pve)
	}
	if pve.Name != "PVE" {
		t.Fatalf("pve name = %q", pve.Name)
	}
	couch, ok := byID["couchdb"]
	if !ok {
		t.Fatal("couchdb missing")
	}
	if couch.ReadTimeout != "3600s" || couch.WriteTimeout != "3600s" {
		t.Fatalf("couchdb timeouts: %+v", couch)
	}
	comic := byID["comic"]
	if comic.Scheme != "http" || comic.Upstream != "192.0.2.30:13001" {
		t.Fatalf("comic parsed wrong: %+v", comic)
	}
	if len(comic.Hosts) != 4 {
		t.Fatalf("comic hosts: %v", comic.Hosts)
	}

	out := render(st)
	st2, err := parseCaddyfile(out)
	if err != nil {
		t.Fatalf("reparse rendered: %v\n%s", err, out)
	}
	if len(st2.Entries) != len(st.Entries) {
		t.Fatalf("round trip entry count %d != %d", len(st2.Entries), len(st.Entries))
	}
	for _, e := range st.Entries {
		var found *Entry
		for i := range st2.Entries {
			if st2.Entries[i].ID == e.ID {
				found = &st2.Entries[i]
				break
			}
		}
		if found == nil {
			t.Fatalf("entry %s lost in round trip", e.ID)
		}
		if found.Upstream != e.Upstream || found.Scheme != e.Scheme || len(found.Hosts) != len(e.Hosts) {
			t.Fatalf("entry %s changed: %+v -> %+v", e.ID, e, *found)
		}
		if found.Extra != e.Extra {
			t.Fatalf("entry %s extra changed: %q -> %q", e.ID, e.Extra, found.Extra)
		}
	}
}

func TestCleanHosts(t *testing.T) {
	got := cleanHosts([]string{"a.com, b.com", "a.com\nc.com"})
	if len(got) != 3 {
		t.Fatalf("got %v", got)
	}
}

func TestExpandHosts(t *testing.T) {
	p := &Panel{store: Store{Suffixes: []string{"example.com", "example.net"}}}
	got := p.expandHosts([]string{"abc", "x.y.z", "abc"})
	want := []string{"abc.example.com", "abc.example.net", "x.y.z"}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}

	bare := &Panel{}
	if out := bare.expandHosts([]string{"abc"}); len(out) != 1 || out[0] != "abc" {
		t.Fatalf("no suffixes should keep hosts literal, got %v", out)
	}
}

func TestParseAndRenderUptimeHA(t *testing.T) {
	caddyfile := `{
	admin 127.0.0.1:2019
}

*.njtech.qzh.su, *.njtech.papercrane.top {
	tls {
		dns cloudflare {env.CLOUDFLARE_API_TOKEN}
	}

	# Uptime Kuma
	@uptime host uptime.njtech.qzh.su uptime.njtech.papercrane.top
	handle @uptime {
		reverse_proxy 10.100.0.108:3003 10.93.9.213:3003 {
			stream_close_delay 1s
			lb_policy first
			lb_try_duration 4s
			lb_try_interval 250ms
			fail_duration 10s
			max_fails 1
			transport http {
				dial_timeout 2s
				response_header_timeout 3s
			}
		}
	}

	handle {
		respond 404
	}
}
`
	st, err := parseCaddyfile(caddyfile)
	if err != nil {
		t.Fatalf("parseCaddyfile: %v", err)
	}
	if len(st.Entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(st.Entries))
	}
	e := st.Entries[0]
	if e.ID != "uptime" || e.Scheme != "http" || e.Upstream != "10.100.0.108:3003 10.93.9.213:3003" {
		t.Fatalf("unexpected basic fields: %+v", e)
	}
	if e.LBPolicy != "first" || e.LBTryDuration != "4s" || e.LBTryInterval != "250ms" ||
		e.FailDuration != "10s" || e.MaxFails != 1 || e.DialTimeout != "2s" || e.ResponseHeaderTimeout != "3s" {
		t.Fatalf("unexpected LB/failover fields: %+v", e)
	}

	rendered := render(st)
	wantBlock := `	# Uptime Kuma
	@uptime host uptime.njtech.qzh.su uptime.njtech.papercrane.top
	handle @uptime {
		reverse_proxy 10.100.0.108:3003 10.93.9.213:3003 {
			stream_close_delay 1s
			lb_policy first
			lb_try_duration 4s
			lb_try_interval 250ms
			fail_duration 10s
			max_fails 1
			transport http {
				dial_timeout 2s
				response_header_timeout 3s
			}
		}
	}`
	if !strings.Contains(rendered, wantBlock) {
		t.Fatalf("rendered Caddyfile missing expected @uptime block:\n%s", rendered)
	}

	st2, err := parseCaddyfile(rendered)
	if err != nil {
		t.Fatalf("re-parse rendered: %v", err)
	}
	if len(st2.Entries) != 1 || st2.Entries[0].LBPolicy != e.LBPolicy ||
		st2.Entries[0].LBTryDuration != e.LBTryDuration ||
		st2.Entries[0].LBTryInterval != e.LBTryInterval ||
		st2.Entries[0].FailDuration != e.FailDuration ||
		st2.Entries[0].MaxFails != e.MaxFails ||
		st2.Entries[0].DialTimeout != e.DialTimeout ||
		st2.Entries[0].ResponseHeaderTimeout != e.ResponseHeaderTimeout ||
		st2.Entries[0].Upstream != e.Upstream {
		t.Fatalf("round-trip mismatch: %+v -> %+v", e, st2.Entries)
	}
}

func TestMultiUpstreamHTTPSRenderAndParse(t *testing.T) {
	st := &Store{
		SiteHosts: "*.example.com",
		Entries: []Entry{
			{
				ID:           "hahttps",
				Name:         "HA HTTPS",
				Hosts:        []string{"ha.example.com"},
				Scheme:       "https",
				Upstream:     "10.0.0.1:8443   10.0.0.2:8443",
				SkipVerify:   true,
				DialTimeout:  "2s",
				ReadTimeout:  "60s",
				LBPolicy:     "round_robin",
				FailDuration: "15s",
				MaxFails:     2,
				Enabled:      true,
			},
		},
	}
	out := render(st)
	if !strings.Contains(out, "reverse_proxy https://10.0.0.1:8443 https://10.0.0.2:8443 {") {
		t.Fatalf("expected https:// prefix on each upstream target, got:\n%s", out)
	}
	if !strings.Contains(out, "dial_timeout 2s") || !strings.Contains(out, "tls_insecure_skip_verify") {
		t.Fatalf("expected transport http options in output:\n%s", out)
	}

	st2, err := parseCaddyfile(out)
	if err != nil {
		t.Fatalf("re-parse multi-upstream https: %v", err)
	}
	got := st2.Entries[0]
	if got.Scheme != "https" || got.Upstream != "10.0.0.1:8443 10.0.0.2:8443" {
		t.Fatalf("parsed scheme/upstream wrong: %+v", got)
	}
	if !got.SkipVerify || got.DialTimeout != "2s" || got.ReadTimeout != "60s" ||
		got.LBPolicy != "round_robin" || got.FailDuration != "15s" || got.MaxFails != 2 {
		t.Fatalf("parsed options wrong: %+v", got)
	}
}

func TestBackwardCompatibilityAndNestedHandle(t *testing.T) {
	legacyJSON := `{
		"id": "legacy",
		"name": "Legacy",
		"hosts": ["legacy.example.com"],
		"scheme": "http",
		"upstream": "10.0.0.5:8080",
		"skip_verify": false,
		"read_timeout": "",
		"write_timeout": "",
		"extra": "",
		"enabled": true
	}`
	var e Entry
	if err := json.Unmarshal([]byte(legacyJSON), &e); err != nil {
		t.Fatalf("unmarshal legacy entry: %v", err)
	}
	out := render(&Store{SiteHosts: "*.example.com", Entries: []Entry{e}})
	for _, unexpected := range []string{"lb_policy", "lb_try_duration", "lb_try_interval", "fail_duration", "max_fails", "dial_timeout", "response_header_timeout", "transport http"} {
		if strings.Contains(out, unexpected) {
			t.Fatalf("legacy entry should not emit %q:\n%s", unexpected, out)
		}
	}

	nestedCaddyfile := `*.example.com {
	# Speedtest
	@speedtest host speedtest.example.com
	handle @speedtest {
		reverse_proxy 172.20.0.11:8080 {
			stream_close_delay 1s
		}
		handle /history* {
			reverse_proxy 127.0.0.1:8990
		}
	}

	handle {
		respond 404
	}
}
`
	st, err := parseCaddyfile(nestedCaddyfile)
	if err != nil {
		t.Fatalf("parse nested handle: %v", err)
	}
	if st.Entries[0].Upstream != "172.20.0.11:8080" {
		t.Fatalf("nested reverse_proxy clobbered primary upstream: %+v", st.Entries[0])
	}
	reRendered := render(st)
	if !strings.Contains(reRendered, "\t\thandle /history* {\n\t\t\treverse_proxy 127.0.0.1:8990\n\t\t}") {
		t.Fatalf("nested handle lost indentation:\n%s", reRendered)
	}
}

func TestUpstreamAddrsAndCheckUpstream(t *testing.T) {
	addrs, err := upstreamAddrs("10.100.0.108:3003   10.93.9.213:3003", "http")
	if err != nil || len(addrs) != 2 || addrs[0] != "10.100.0.108:3003" || addrs[1] != "10.93.9.213:3003" {
		t.Fatalf("unexpected addrs=%v err=%v", addrs, err)
	}
	addrsHTTPS, err := upstreamAddrs("10.0.0.1 10.0.0.2:8443", "https")
	if err != nil || len(addrsHTTPS) != 2 || addrsHTTPS[0] != "10.0.0.1:443" || addrsHTTPS[1] != "10.0.0.2:8443" {
		t.Fatalf("unexpected https addrs=%v err=%v", addrsHTTPS, err)
	}
	if _, err := upstreamAddrs("   ", "http"); err == nil {
		t.Fatal("expected error for empty upstream")
	}
	if _, err := upstreamAddrs("10.0.0.1/path", "http"); err == nil {
		t.Fatal("expected error for upstream containing path")
	}

	ln1, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln1.Close()
	ln2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln2.Close()

	p := &Panel{}
	bodyOK, _ := json.Marshal(map[string]string{
		"scheme":   "http",
		"upstream": ln1.Addr().String() + " " + ln2.Addr().String(),
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/check-upstream", bytes.NewReader(bodyOK))
	p.apiCheckUpstream(rec, req)
	var respOK struct {
		Ok        bool     `json:"ok"`
		Addresses []string `json:"addresses"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &respOK); err != nil {
		t.Fatal(err)
	}
	if !respOK.Ok || len(respOK.Addresses) != 2 {
		t.Fatalf("expected all targets ok, got %s", rec.Body.String())
	}

	lnDead, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadAddr := lnDead.Addr().String()
	lnDead.Close()

	bodyPartial, _ := json.Marshal(map[string]string{
		"scheme":   "http",
		"upstream": ln1.Addr().String() + " " + deadAddr,
	})
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/api/check-upstream", bytes.NewReader(bodyPartial))
	p.apiCheckUpstream(rec2, req2)
	var respFail struct {
		Ok    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &respFail); err != nil {
		t.Fatal(err)
	}
	if respFail.Ok || !strings.Contains(respFail.Error, deadAddr) {
		t.Fatalf("expected failure referencing %s, got %s", deadAddr, rec2.Body.String())
	}
}

func TestExtraSitesUpstreamHostFlushIntervalAndCustomEntry(t *testing.T) {
	caddyfile := `{
	admin 127.0.0.1:2019
}

*.qzh.su, *.papercrane.top {
	tls {
		dns cloudflare {env.CLOUDFLARE_API_TOKEN}
	}

	# Scripts
	@scripts host scripts.qzh.su scripts.papercrane.top
	handle @scripts {
		root * /srv/scripts/www
		@sh path *.sh
		header @sh Content-Type "text/plain; charset=utf-8"
		file_server
	}

	# Grafana
	@grafana host grafana.qzh.su grafana.papercrane.top
	handle @grafana {
		reverse_proxy https://10.93.9.202:443 {
			stream_close_delay 1s
			flush_interval -1
			header_up Host grafana.njtech.qzh.su
			transport http {
				tls_server_name grafana.njtech.qzh.su
			}
		}
	}

	handle {
		respond 404
	}
}

:8443 {
	@speed host speed.qzh.su
	handle @speed {
		reverse_proxy 127.0.0.1:8923 {
			flush_interval -1
		}
	}
}

http://:8924 {
	reverse_proxy 10.93.9.202:8989
}
`
	st, err := parseCaddyfile(caddyfile)
	if err != nil {
		t.Fatalf("parseCaddyfile: %v", err)
	}
	if len(st.Entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(st.Entries))
	}
	if !strings.Contains(st.ExtraSites, ":8443 {") || !strings.Contains(st.ExtraSites, "http://:8924 {") {
		t.Fatalf("ExtraSites lost trailing site blocks: %q", st.ExtraSites)
	}

	scripts := st.Entries[0]
	if scripts.Upstream != "" || !strings.Contains(scripts.Extra, "file_server") {
		t.Fatalf("custom entry parsed wrong: %+v", scripts)
	}

	grafana := st.Entries[1]
	if grafana.Scheme != "https" || grafana.Upstream != "10.93.9.202:443" ||
		grafana.FlushInterval != "-1" || grafana.UpstreamHost != "grafana.njtech.qzh.su" || grafana.SkipVerify {
		t.Fatalf("grafana parsed wrong: %+v", grafana)
	}

	rendered := render(st)
	if strings.Contains(rendered, "handle @scripts {\n\t\treverse_proxy") {
		t.Fatalf("custom-only entry should not emit reverse_proxy:\n%s", rendered)
	}
	for _, want := range []string{
		"flush_interval -1",
		"header_up Host grafana.njtech.qzh.su",
		"tls_server_name grafana.njtech.qzh.su",
		"file_server",
		":8443 {",
		"http://:8924 {",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered missing %q:\n%s", want, rendered)
		}
	}

	st2, err := parseCaddyfile(rendered)
	if err != nil {
		t.Fatalf("reparse rendered: %v", err)
	}
	if len(st2.Entries) != 2 || st2.Entries[0].Extra != scripts.Extra ||
		st2.Entries[1].UpstreamHost != grafana.UpstreamHost ||
		st2.Entries[1].FlushInterval != grafana.FlushInterval ||
		strings.TrimSpace(st2.ExtraSites) != strings.TrimSpace(st.ExtraSites) {
		t.Fatalf("round-trip mismatch:\nwant=%+v\ngot=%+v", st, st2)
	}

	// API allows empty upstream when extra is non-empty.
	p := &Panel{store: Store{SiteHosts: "*.example.com"}}
	body, _ := json.Marshal(Entry{
		ID:      "scripts",
		Name:    "Scripts",
		Hosts:   []string{"scripts.example.com"},
		Extra:   "file_server",
		Enabled: true,
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/entries", bytes.NewReader(body))
	p.apiCreateEntry(rec, req)
	// Will fail at /adapt because no caddy admin is running, NOT at 400 validation "域名和上游/自定义指令不能同时为空".
	if strings.Contains(rec.Body.String(), "不能为空") {
		t.Fatalf("API rejected custom-only entry with empty upstream: %s", rec.Body.String())
	}
}
