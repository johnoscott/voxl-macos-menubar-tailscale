package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

type fakeSvc struct {
	pid    int
	starts int
	plist  string
	onRun  func()
}

func (f *fakeSvc) status() svcStatus         { return svcStatus{Loaded: f.pid > 0, PID: f.pid} }
func (f *fakeSvc) writePlist(b []byte) error { f.plist = string(b); return nil }
func (f *fakeSvc) stop() error               { f.pid = 0; return nil }
func (f *fakeSvc) start(b []byte) error {
	f.plist, f.pid = string(b), 999999
	f.starts++
	if f.onRun != nil {
		f.onRun()
	}
	return nil
}

type fakeKC struct{ pw string }

func (f *fakeKC) get() (string, error) {
	if f.pw == "" {
		return "", errors.New("none")
	}
	return f.pw, nil
}
func (f *fakeKC) exists() bool        { return f.pw != "" }
func (f *fakeKC) set(pw string) error { f.pw = pw; return checkPassword(pw) }

func setup(t *testing.T) (*controller, *fakeSvc, *fakeKC) {
	t.Helper()
	p := paths{t.TempDir()}
	os.MkdirAll(p.dir(), 0o700)
	s, k := &fakeSvc{}, &fakeKC{pw: "secret-password-1"}
	c, err := newController(p, s, k)
	if err != nil {
		t.Fatal(err)
	}
	c.nodeName = "voxl-m1max.example.ts.net"
	return c, s, k
}

// fakeVoxl answers like voxl on the configured port.
func fakeVoxl(t *testing.T, c *controller, viewers *int) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.Write([]byte("ok"))
		case "/stats":
			if r.Header.Get("Authorization") != "Bearer secret-password-1" {
				w.WriteHeader(401)
				return
			}
			cl := make([]int, *viewers)
			json.NewEncoder(w).Encode(map[string]any{"clients": cl})
		default:
			w.Write([]byte("voxl host=" + r.Host))
		}
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	c.cfg.Port, _ = strconv.Atoi(u.Port())
}

func TestDefaultsMatchTodaysSetup(t *testing.T) {
	c := defaultConfig()
	c.ExtraHosts = []string{"m1max.example.ts.net"}
	got := strings.Join(c.voxlArgs("voxl-m1max.example.ts.net."), " ")
	want := "--addr=127.0.0.1 --port=6901 --file-transfers=none --allowed-hosts=voxl-m1max.example.ts.net,m1max.example.ts.net"
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestValidate(t *testing.T) {
	bad := map[string]func(*Config){
		"port":            func(c *Config) { c.Port = 80 },
		"transfers":       func(c *Config) { c.FileTransfers = "all" },
		"root":            func(c *Config) { c.FilesRoot = "relative" },
		"host wildcard":   func(c *Config) { c.ExtraHosts = []string{"*"} },
		"host suffix":     func(c *Config) { c.ExtraHosts = []string{".example.com"} },
		"host list":       func(c *Config) { c.ExtraHosts = []string{"a.com,*"} },
		"login":           func(c *Config) { c.AllowedLogins = []string{"someone"} },
		"hostname":        func(c *Config) { c.Hostname = "a.b" },
		"hostname empty":  func(c *Config) { c.Hostname = "" },
		"autostop":        func(c *Config) { c.AutoStopMinutes = -1 },
		"display":         func(c *Config) { c.Display = "1 --addr=0.0.0.0" },
		"flag addr":       func(c *Config) { c.ExtraFlags = []string{"--addr=0.0.0.0"} },
		"flag underscore": func(c *Config) { c.ExtraFlags = []string{"--enable_basic_auth=false"} },
		"flag tls":        func(c *Config) { c.ExtraFlags = []string{"--tls"} },
		"flag no dashes":  func(c *Config) { c.ExtraFlags = []string{"0.0.0.0"} },
		"flag space":      func(c *Config) { c.ExtraFlags = []string{"--crf 20"} },
		"flag empty":      func(c *Config) { c.ExtraFlags = []string{"--=x"} },
	}
	for name, f := range bad {
		c := defaultConfig()
		f(&c)
		c.normalize()
		if c.validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	c := defaultConfig()
	c.ExtraFlags = []string{" --crf=20 ", "--adaptive-threads"}
	c.normalize()
	if err := c.validate(); err != nil {
		t.Fatal(err)
	}
	a := c.voxlArgs("x")
	if a[0] != "--crf=20" || !slices.Contains(a, "--addr=127.0.0.1") {
		t.Fatal(a)
	}
}

func TestBrokenConfigIsAnError(t *testing.T) {
	p := paths{t.TempDir()}
	os.MkdirAll(p.dir(), 0o700)
	os.WriteFile(p.config(), []byte("{"), 0o600)
	if _, err := newController(p, &fakeSvc{}, &fakeKC{}); err == nil {
		t.Fatal("accepted")
	}
}

func TestPlist(t *testing.T) {
	p := paths{"/h&me"}
	c := defaultConfig()
	s := string(voxlPlist(c, p))
	if !strings.Contains(s, "<key>RunAtLoad</key><true/>") || !strings.Contains(s, "SuccessfulExit") || !strings.Contains(s, "/h&amp;me/") {
		t.Fatal(s)
	}
	c.WebStartBlocked, c.RestartOnCrash = true, false
	s = string(voxlPlist(c, p))
	if !strings.Contains(s, "<key>RunAtLoad</key><false/>") || strings.Contains(s, "KeepAlive") {
		t.Fatal(s)
	}
}

func TestParsePrint(t *testing.T) {
	s := parsePrint("gui/502/x = {\n\tstate = running\n\tpid = 42\n\tlast exit code = 1\n\tsub = {\n\t\tpid = 7\n\t}\n}")
	if s.PID != 42 || s.LastExit != "1" || !s.Loaded {
		t.Fatal(s)
	}
}

func TestMayControl(t *testing.T) {
	for _, x := range []struct {
		tagged     bool
		user, self int64
		login      string
		want       bool
	}{
		{false, 1, 1, "me@x.com", true},
		{true, 1, 1, "me@x.com", false}, // tagged device
		{false, 2, 1, "other@x.com", false},
		{false, 2, 1, "Friend@x.com", true},
		{true, 2, 1, "friend@x.com", false},
		{false, 0, 0, "", false},
	} {
		if got := mayControl(x.tagged, x.user, x.self, x.login, []string{"friend@x.com"}); got != x.want {
			t.Errorf("%+v: %v", x, got)
		}
	}
}

func webReq(h http.Handler, method, path string, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "https://voxl-m1max.example.ts.net"+path, strings.NewReader("{}"))
	for k, v := range hdr {
		if k == "Host" {
			r.Host = v
		}
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestGuard(t *testing.T) {
	c, s, _ := setup(t)
	v := 0
	fakeVoxl(t, c, &v)
	ok := func(context.Context, string) (string, bool) { return "me@x.com", true }
	no := func(context.Context, string) (string, bool) { return "other@x.com", false }
	good := map[string]string{"Origin": "https://voxl-m1max.example.ts.net", "X-Voxl-Control": "1"}
	h := webHandler(c, ok)

	for _, p := range []string{"/_voxl/", "/_voxl/api/state"} {
		if w := webReq(webHandler(c, no), "GET", p, nil); w.Code != 403 {
			t.Errorf("stranger got %s: %d", p, w.Code)
		}
	}
	for name, hdr := range map[string]map[string]string{
		"no origin":    {"X-Voxl-Control": "1"},
		"other origin": {"Origin": "https://evil.example", "X-Voxl-Control": "1"},
		"no header":    {"Origin": "https://voxl-m1max.example.ts.net"},
		"other host":   {"Origin": "https://voxl-m1max.example.ts.net", "X-Voxl-Control": "1", "Host": "127.0.0.1:443"},
	} {
		if w := webReq(h, "POST", "/_voxl/api/start", hdr); w.Code != 403 {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	if w := webReq(webHandler(c, no), "POST", "/_voxl/api/start", good); w.Code != 403 || s.starts != 0 {
		t.Fatal("stranger could start")
	}
	if w := webReq(h, "GET", "/_voxl/api/start", good); w.Code == 200 || s.starts != 0 {
		t.Fatal("GET started voxl")
	}
	if w := webReq(h, "POST", "/_voxl/api/start", good); w.Code != 200 || s.starts != 1 {
		t.Fatal(w.Code, w.Body.String())
	}
	// The web may not reach Mac-only actions.
	for _, p := range []string{"config", "password", "stop-for-good", "allow-web", "tailscale/logout"} {
		if w := webReq(h, "POST", "/_voxl/api/"+p, good); w.Code != 404 {
			t.Errorf("%s: %d", p, w.Code)
		}
	}
	if strings.Contains(webReq(h, "GET", "/_voxl/api/state", nil).Body.String(), "secret-password") {
		t.Fatal("password leaked")
	}
}

func TestBlockedStopsWebStart(t *testing.T) {
	c, s, _ := setup(t)
	v := 0
	fakeVoxl(t, c, &v)
	s.pid = 5
	if err := c.setBlocked(true); err != nil {
		t.Fatal(err)
	}
	if s.pid != 0 || !strings.Contains(s.plist, "<key>RunAtLoad</key><false/>") {
		t.Fatal("not stopped for good")
	}
	if err := c.start(true); !errors.Is(err, errBlocked) {
		t.Fatal(err)
	}
	if err := c.restart(true); !errors.Is(err, errBlocked) || s.starts != 0 {
		t.Fatal(err)
	}
	if err := c.start(false); err != nil { // the Mac itself may
		t.Fatal(err)
	}
}

func TestNoPasswordNoStart(t *testing.T) {
	c, s, k := setup(t)
	k.pw = ""
	c.cfg.Auth = authBoth
	if c.start(false) == nil || s.starts != 0 {
		t.Fatal("started without a password")
	}
}

// The script is run for real, with a stand-in for voxl and an empty home (so no Keychain password).
func TestVoxlStart(t *testing.T) {
	c, _, _ := setup(t)
	c.setNode("voxl-m1max-1.example.ts.net.")
	b, _ := os.ReadFile(c.p.args())
	if !strings.Contains(string(b), "--addr=127.0.0.1\n") || !strings.Contains(string(b), "voxl-m1max-1.example.ts.net") {
		t.Fatal(string(b))
	}
	if st, _ := os.Stat(c.p.args()); st.Mode().Perm() != 0o600 {
		t.Fatal(st.Mode())
	}
	if err := c.writeStart(); err != nil {
		t.Fatal(err)
	}
	// Same script, with the Keychain call and voxl swapped out.
	c.cfg.Auth = authPassword
	c.cfg.ExtraFlags = []string{"--title=a $(touch x) 'b' *"}
	if err := c.writeArgs(c.cfg); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(c.p.home, ".local/bin"), 0o755)
	fake := "#!/bin/zsh -f\nprint -rl -- \"$@\"\nprint -r -- \"pw=$VOXL_PASSWORD other=$VOXL_OTHER\"\n"
	os.WriteFile(filepath.Join(c.p.home, ".local/bin/voxl"), []byte(fake), 0o755)
	s, _ := os.ReadFile(c.p.start())
	script := strings.Replace(string(s), "/usr/bin/security find", "print pw1; : find", 1)
	f := filepath.Join(c.p.home, "start-test")
	os.WriteFile(f, []byte(script), 0o755)
	cmd := exec.Command("/bin/zsh", "-f", f)
	cmd.Dir = c.p.home
	cmd.Env = []string{"HOME=" + c.p.home, "VOXL_OTHER=leak", "PATH=/usr/bin:/bin"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatal(err, string(out))
	}
	want := strings.Join(c.cfg.voxlArgs(c.node()), "\n") + "\npw=pw1 other=\n"
	if string(out) != want {
		t.Fatalf("got %q want %q", out, want)
	}
	if c.runningSource() != "keychain" || c.password() != "secret-password-1" {
		t.Fatal(c.runningSource())
	}
	// Tailscale sign-in: a fresh secret at every start, readable by the owner only.
	c.cfg.Auth = authTailscale
	seen := map[string]bool{}
	for range 2 {
		if err := c.writeArgs(c.cfg); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("/bin/zsh", "-f", f)
		cmd.Env = []string{"HOME=" + c.p.home, "PATH=/usr/bin:/bin"}
		out, err := cmd.CombinedOutput()
		pw := c.password()
		if err != nil || len(pw) != 64 || seen[pw] || !strings.Contains(string(out), "pw="+pw+" ") {
			t.Fatal(err, string(out))
		}
		seen[pw] = true
	}
	if st, _ := os.Stat(c.p.secret()); st.Mode().Perm() != 0o600 || c.runningSource() != "session" {
		t.Fatal(st.Mode())
	}
	if !slices.Equal(c.runningArgs(), c.cfg.voxlArgs(c.node())) {
		t.Fatal(c.runningArgs())
	}
}

func TestProxy(t *testing.T) {
	c, _, _ := setup(t)
	ok := func(context.Context, string) (string, bool) { return "me@x.com", true }
	c.cfg.Port = 1 // nothing listens here
	h := webHandler(c, ok)
	if w := webReq(h, "GET", "/", nil); w.Code != 302 || w.Header().Get("Location") != "/_voxl/" {
		t.Fatal(w.Code)
	}
	if w := webReq(h, "GET", "/stats", nil); w.Code != 502 {
		t.Fatal(w.Code)
	}
	v := 0
	fakeVoxl(t, c, &v)
	if w := webReq(h, "GET", "/", nil); w.Body.String() != "voxl host=voxl-m1max.example.ts.net" {
		t.Fatal(w.Body.String())
	}
}

func TestAutoStop(t *testing.T) {
	c, s, _ := setup(t)
	v := 1
	fakeVoxl(t, c, &v)
	now := time.Now()
	c.now = func() time.Time { return now }
	c.cfg.AutoStopMinutes = 15
	s.pid = 999999
	step := func(d time.Duration) { now = now.Add(d); c.tick() }
	step(0)
	step(60 * time.Minute)
	if s.pid == 0 {
		t.Fatal("stopped while watched")
	}
	v = 0
	step(14 * time.Minute)
	if s.pid == 0 {
		t.Fatal("too early")
	}
	v = 0
	good := c.cfg.Port
	c.cfg.Port = 1 // no answer is not "nobody"
	step(20 * time.Minute)
	if s.pid == 0 {
		t.Fatal("stopped on no answer")
	}
	c.cfg.Port = good
	step(16 * time.Minute)
	if s.pid != 0 {
		t.Fatal("did not stop")
	}
	c.cfg.AutoStopMinutes, s.pid = 0, 999999
	step(600 * time.Minute)
	if s.pid == 0 {
		t.Fatal("0 means never")
	}
}

func TestVoxlLog(t *testing.T) {
	old := "[t ERROR voxl] old\n"
	sc, in, e := readVoxlLog(old + "[t INFO  voxl::mac] display 0: id 85, x\n[t ERROR voxl::mac] Screen Recording permission is missing: x\n[t WARN  voxl::mac] Accessibility permission is missing\n[t ERROR voxl] video init failed token=abc\n")
	if sc != "missing" || in != "missing" || e != "video init failed token=…" {
		t.Fatal(sc, in, e)
	}
	if sc, in, e = readVoxlLog(old + "[t INFO  voxl::mac] display 0: id 85, x\n"); sc != "ok" || in != "ok" || e != "" {
		t.Fatal(sc, in, e)
	}
}

func TestParseServe(t *testing.T) {
	j := `{"TCP":{"443":{"HTTPS":true}},"Web":{"m1max.x.ts.net:443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:6901"}}}}}`
	if parseServe(j, 6901) != "https://m1max.x.ts.net" || parseServe(j, 7000) != "" {
		t.Fatal("parse")
	}
	if parseServe(strings.Replace(j, `"/":{`, `"/b":{"Proxy":"x"},"/":{`, 1), 6901) != "" {
		t.Fatal("would remove other handlers")
	}
}

func TestSocket(t *testing.T) {
	c, _, _ := setup(t)
	dir, _ := os.MkdirTemp("/tmp", "vx") // unix socket paths are short
	defer os.RemoveAll(dir)
	c.p = paths{dir}
	os.MkdirAll(c.p.dir(), 0o700)
	ln, err := listenSock(c.p)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go serveSock(ctx, ln, sockHandler(c, &tsManager{c: c}))
	if st, _ := os.Stat(c.p.sock()); st.Mode().Perm() != 0o600 {
		t.Fatal(st.Mode())
	}
	if _, err := listenSock(c.p); err == nil {
		t.Fatal("second daemon could take the socket")
	}
	cl := &http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return net.Dial("unix", c.p.sock()) }}}
	r, err := cl.Post("http://x/config", "application/json", strings.NewReader(`{"auto_stop_minutes":15}`))
	if err != nil || r.StatusCode != 200 || c.config().AutoStopMinutes != 15 || c.config().Port != 6901 {
		t.Fatal(err, c.config())
	}
	if r, _ = cl.Post("http://x/config", "application/json", strings.NewReader(`{"extra_flags":["--addr=0.0.0.0"]}`)); r.StatusCode != 400 {
		t.Fatal(r.StatusCode)
	}
	if st, _ := os.Stat(c.p.config()); st.Mode().Perm() != 0o600 {
		t.Fatal(st.Mode())
	}
}

func TestAccessModes(t *testing.T) {
	c, _, _ := setup(t)
	var gotAuth, gotHost string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotHost = r.Header.Get("Authorization"), r.Host
		if gotAuth != "Bearer sess" && gotAuth != "Basic typed" {
			w.Header().Set("WWW-Authenticate", "Basic")
			w.WriteHeader(401)
		}
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	c.cfg.Port, _ = strconv.Atoi(u.Port())
	os.WriteFile(c.p.runningAuth(), []byte("session\n"), 0o600)
	os.WriteFile(c.p.secret(), []byte("sess\n"), 0o600)
	me := webHandler(c, func(context.Context, string) (string, bool) { return "me", true })
	other := webHandler(c, func(context.Context, string) (string, bool) { return "other", false })

	for _, x := range []struct {
		mode string
		h    http.Handler
		hdr  map[string]string
		code int
		auth string
	}{
		{authTailscale, me, nil, 200, "Bearer sess"},
		{authTailscale, me, map[string]string{"Authorization": "Basic wrong"}, 200, "Bearer sess"}, // replaced
		{authTailscale, other, nil, 403, "-"},
		{authTailscale, other, map[string]string{"Authorization": "Basic typed"}, 403, "-"},
		{authTailscale, me, map[string]string{"Host": "localhost"}, 403, "-"},
		{authTailscale, me, map[string]string{"Host": "127.0.0.1"}, 403, "-"},
		{authBoth, me, nil, 401, ""},
		{authBoth, me, map[string]string{"Authorization": "Basic typed"}, 200, "Basic typed"},
		{authBoth, other, map[string]string{"Authorization": "Basic typed"}, 403, "-"},
		{authPassword, other, map[string]string{"Authorization": "Basic typed"}, 200, "Basic typed"},
		{authPassword, other, nil, 401, ""}, // never signed in for anyone
	} {
		c.cfg.Auth, gotAuth, gotHost = x.mode, "-", ""
		for _, p := range []string{"/", "/screenshot", "/ws", "/files/list"} {
			w := webReq(x.h, "GET", p, x.hdr)
			if w.Code != x.code || gotAuth != x.auth {
				t.Errorf("%s %s %v: %d auth %q", x.mode, p, x.hdr, w.Code, gotAuth)
			}
			if w.Code == 200 && (gotHost != "voxl-m1max.example.ts.net" || w.Header().Get("X-Frame-Options") != "DENY") {
				t.Errorf("host %q frame %q", gotHost, w.Header().Get("X-Frame-Options"))
			}
		}
	}
	// A stale secret must not make the browser ask for a password.
	c.cfg.Auth = authTailscale
	os.WriteFile(c.p.secret(), []byte("old\n"), 0o600)
	if w := webReq(me, "GET", "/", nil); w.Code != 401 || w.Header().Get("WWW-Authenticate") != "" {
		t.Fatal(w.Code, w.Header())
	}
}

func TestOtherSitesAreRefused(t *testing.T) {
	c, _, _ := setup(t)
	v := 0
	fakeVoxl(t, c, &v)
	h := webHandler(c, func(context.Context, string) (string, bool) { return "me", true })
	own := "https://voxl-m1max.example.ts.net"
	for _, x := range []struct {
		path string
		hdr  map[string]string
		want int
	}{
		{"/ws", map[string]string{"Origin": "https://evil.example"}, 403},
		{"/ws", map[string]string{"Origin": "null"}, 403},
		{"/ws", map[string]string{"Origin": own}, 200},
		{"/screenshot", map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "no-cors", "Sec-Fetch-Dest": "image"}, 403},
		{"/screenshot", map[string]string{"Sec-Fetch-Site": "same-site"}, 403}, // another machine of the tailnet
		{"/screenshot", map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}, 403},
		{"/", map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe"}, 403},
		{"/", map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}, 200},
		{"/", map[string]string{"Sec-Fetch-Site": "none"}, 200},
		{"/client.js", map[string]string{"Sec-Fetch-Site": "same-origin"}, 200},
	} {
		if w := webReq(h, "GET", x.path, x.hdr); w.Code != x.want {
			t.Errorf("%s %v: %d", x.path, x.hdr, w.Code)
		}
	}
}

func TestAccessChangeDropsViewers(t *testing.T) {
	c, _, k := setup(t)
	r, done := c.track(httptest.NewRequest("GET", "/ws", nil))
	defer done()
	if err := c.setAutoStop(5); err != nil || r.Context().Err() != nil {
		t.Fatal("dropped by an unrelated change", err)
	}
	n := c.config()
	n.Auth = authBoth
	if err := c.setConfig(n); err != nil || r.Context().Err() == nil {
		t.Fatal("still connected", err)
	}
	k.pw = ""
	n.Auth = authPassword
	if c.setConfig(n) == nil {
		t.Fatal("password mode without a password")
	}
	n.Auth = "none"
	if c.setConfig(n) == nil {
		t.Fatal("unknown mode accepted")
	}
	// Older config files have no auth setting: they get the default.
	os.WriteFile(c.p.config(), []byte(`{"port":6901}`), 0o600)
	if l, err := loadConfig(c.p.config()); err != nil || l.Auth != authTailscale {
		t.Fatal(l.Auth, err)
	}
}

func TestDefaultHostname(t *testing.T) {
	if h := defaultHostname(); !hostLabel.MatchString(h) || !strings.HasPrefix(h, "voxl") {
		t.Fatalf("defaultHostname() = %q", h)
	}
}

// voxl started before the first login has no allowed host; once the node has a name it must restart.
func TestNewNodeNameRestartsVoxl(t *testing.T) {
	c, s, _ := setup(t)
	c.setNode("")
	s.pid = 4242
	os.WriteFile(c.p.runningArgs(), []byte("--addr=127.0.0.1\n"), 0o600)
	c.setNode("voxl-m1b.example.ts.net.")
	if s.starts != 1 {
		t.Fatalf("starts = %d, want 1", s.starts)
	}
	s2 := s.starts
	os.WriteFile(c.p.runningArgs(), []byte(strings.Join(c.config().voxlArgs("voxl-m1b.example.ts.net"), "\n")+"\n"), 0o600)
	c.setNode("voxl-m1b.example.ts.net.")
	if s.starts != s2 {
		t.Fatal("restarted for the same name")
	}
}

func TestIsVoxlNode(t *testing.T) {
	for h, want := range map[string]bool{"voxl-m1b": true, "VOXL-M1MAX3": true, "voxl": true, "voxlx": false, "m1b": false, "switchboard-m1max": false} {
		if isVoxlNode(h) != want {
			t.Errorf("isVoxlNode(%q) != %v", h, want)
		}
	}
}
