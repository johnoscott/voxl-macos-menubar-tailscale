package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

//go:embed voxl-start
var voxlStart []byte

type tailscaleState struct {
	State     string `json:"state"` // off, starting, needs-login, needs-approval, running, error
	Name      string `json:"name"`
	URL       string `json:"url"`
	Login     string `json:"login"`
	AuthURL   string `json:"auth_url"`
	KeyExpiry string `json:"key_expiry"` // RFC 3339, empty = does not expire
	Error     string `json:"error"`
}

type State struct {
	Voxl          string         `json:"voxl"` // stopped, starting, running, failing
	PID           int            `json:"pid"`
	Viewers       int            `json:"viewers"`
	LastError     string         `json:"last_error"`
	RestartNeeded bool           `json:"restart_needed"`
	PasswordSet   bool           `json:"password_set"`
	ScreenPerm    string         `json:"screen_permission"` // ok, missing, unknown
	InputPerm     string         `json:"input_permission"`
	Blocked       bool           `json:"web_start_blocked"`
	AutoStop      int            `json:"auto_stop_minutes"`
	Auth          string         `json:"auth"`
	Tailscale     tailscaleState `json:"tailscale"`
}

// controller is the one place that changes anything. actMu serialises actions; mu guards fields.
type controller struct {
	p   paths
	svc service
	kc  keychain

	actMu sync.Mutex

	mu        sync.Mutex
	cfg       Config
	ts        tailscaleState
	nodeName  string
	viewers   int                                  // last known from voxl
	live      map[*http.Request]context.CancelFunc // open /ws connections
	conns     int                                  // /ws connections going through the proxy
	pw        string
	idleSince time.Time
	watched   int // pid being watched for exit
	subs      map[chan struct{}]struct{}

	onTailscale func(old, new Config) // set by the tailscale manager
	now         func() time.Time
}

func newController(p paths, svc service, kc keychain) (*controller, error) {
	cfg, err := loadConfig(p.config())
	if err != nil {
		return nil, err
	}
	return &controller{
		p: p, svc: svc, kc: kc, cfg: cfg, nodeName: loadRuntime(p).NodeName,
		ts: tailscaleState{State: "off"}, subs: map[chan struct{}]struct{}{}, live: map[*http.Request]context.CancelFunc{}, now: time.Now,
	}, nil
}

func (c *controller) config() Config {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := c.cfg
	d.ExtraHosts, d.ExtraFlags, d.AllowedLogins = slices.Clone(d.ExtraHosts), slices.Clone(d.ExtraFlags), slices.Clone(d.AllowedLogins)
	return d
}

func (c *controller) subscribe() chan struct{} {
	ch := make(chan struct{}, 1)
	c.mu.Lock()
	c.subs[ch] = struct{}{}
	c.mu.Unlock()
	return ch
}

func (c *controller) unsubscribe(ch chan struct{}) {
	c.mu.Lock()
	delete(c.subs, ch)
	c.mu.Unlock()
}

func (c *controller) changed() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for ch := range c.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

var voxlHTTP = &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, Proxy: nil}}

func (c *controller) healthy() bool {
	r, err := voxlHTTP.Get(c.config().target().String() + "/healthz")
	if err != nil {
		return false
	}
	r.Body.Close()
	return r.StatusCode == 200
}

// runningSource is where the running voxl got its password from.
func (c *controller) runningSource() string {
	b, _ := os.ReadFile(c.p.runningAuth())
	return strings.TrimSpace(string(b))
}

// password is what the running voxl accepts. The session secret changes at every voxl start, so it
// is read each time; the Keychain is asked once.
func (c *controller) password() string {
	if c.runningSource() == "session" {
		b, _ := os.ReadFile(c.p.secret())
		return strings.TrimSpace(string(b))
	}
	c.mu.Lock()
	pw := c.pw
	c.mu.Unlock()
	if pw != "" {
		return pw
	}
	pw, _ = c.kc.get()
	c.mu.Lock()
	c.pw = pw
	c.mu.Unlock()
	return pw
}

func (c *controller) forgetPassword() {
	c.mu.Lock()
	c.pw = ""
	c.mu.Unlock()
}

// needsPassword: the mode asks people for the voxl password, and there is none.
func (c *controller) needsPassword(cfg Config) bool {
	return cfg.Auth != authTailscale && !c.kc.exists()
}

// countViewers asks voxl; -1 means it did not answer.
func (c *controller) countViewers() int {
	req, _ := http.NewRequest("GET", c.config().target().String()+"/stats", nil)
	req.Header.Set("Authorization", "Bearer "+c.password())
	r, err := voxlHTTP.Do(req)
	if err != nil {
		return -1
	}
	defer r.Body.Close()
	if r.StatusCode == 401 {
		c.forgetPassword()
	}
	var s struct {
		Clients []json.RawMessage `json:"clients"`
	}
	if r.StatusCode != 200 || json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&s) != nil {
		return -1
	}
	return len(s.Clients)
}

func (c *controller) state() State {
	st := c.svc.status()
	cfg := c.config()
	s := State{Voxl: "stopped", PID: st.PID, Blocked: cfg.WebStartBlocked, AutoStop: cfg.AutoStopMinutes, Auth: cfg.Auth, PasswordSet: c.kc.exists()}
	switch {
	case st.PID > 0 && c.healthy():
		s.Voxl = "running"
		if n := c.countViewers(); n >= 0 {
			s.Viewers = n
			c.mu.Lock()
			c.viewers = n
			c.mu.Unlock()
		}
		c.markGood(cfg)
	case st.PID > 0:
		s.Voxl = "starting"
	case st.Loaded && st.LastExit != "" && st.LastExit != "0" && !strings.HasPrefix(st.LastExit, "("):
		s.Voxl = "failing"
	}
	if st.PID > 0 {
		c.watchExit(st.PID)
		s.RestartNeeded = !slices.Equal(c.runningArgs(), cfg.voxlArgs(c.node())) || c.runningSource() != cfg.secretSource()
	}
	lg := readTail(c.p.voxlLog(), 64<<10)
	s.ScreenPerm, s.InputPerm, s.LastError = readVoxlLog(lg)
	if s.Voxl == "running" {
		s.LastError = ""
	}
	c.mu.Lock()
	s.Tailscale = c.ts
	c.mu.Unlock()
	return s
}

func (c *controller) node() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nodeName
}

func (c *controller) runningArgs() (a []string) {
	if b, err := os.ReadFile(c.p.runningArgs()); err == nil {
		a = strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	}
	return a
}

// markGood remembers the config voxl is really running with, once it answers.
func (c *controller) markGood(cfg Config) {
	if !slices.Equal(c.runningArgs(), cfg.voxlArgs(c.node())) {
		return
	}
	old, err := loadConfig(c.p.good())
	if _, serr := os.Stat(c.p.good()); serr == nil && err == nil && reflect.DeepEqual(old, cfg) {
		return
	}
	_ = writeJSON(c.p.good(), cfg)
}

func (c *controller) watchExit(pid int) {
	c.mu.Lock()
	if c.watched == pid {
		c.mu.Unlock()
		return
	}
	c.watched = pid
	c.mu.Unlock()
	go func() {
		waitExit(pid)
		c.changed()
	}()
}

var errBlocked = errors.New("starting from the web is blocked on the Mac")

func (c *controller) start(web bool) error {
	c.actMu.Lock()
	defer c.actMu.Unlock()
	return c.startLocked(web)
}

func (c *controller) startLocked(web bool) error {
	cfg := c.config()
	if web && cfg.WebStartBlocked {
		return errBlocked
	}
	if c.needsPassword(cfg) {
		return errors.New("set a password first")
	}
	if c.svc.status().PID > 0 {
		return nil
	}
	return c.launch(cfg)
}

func (c *controller) launch(cfg Config) error {
	defer c.changed()
	c.mu.Lock()
	c.idleSince = c.now()
	c.pw = ""
	c.mu.Unlock()
	if err := c.writeArgs(cfg); err != nil {
		return err
	}
	if err := c.svc.start(voxlPlist(cfg, c.p)); err != nil {
		return err
	}
	for range 40 { // up to about 10 s
		if c.healthy() {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	if _, _, e := readVoxlLog(readTail(c.p.voxlLog(), 64<<10)); e != "" {
		return errors.New("voxl did not start: " + e)
	}
	return errors.New("voxl has not answered yet; see its log")
}

func (c *controller) stop() error {
	c.actMu.Lock()
	defer c.actMu.Unlock()
	defer c.changed()
	return c.svc.stop()
}

func (c *controller) restart(web bool) error {
	c.actMu.Lock()
	defer c.actMu.Unlock()
	cfg := c.config()
	if web && cfg.WebStartBlocked {
		return errBlocked
	}
	if c.needsPassword(cfg) {
		return errors.New("set a password first")
	}
	return c.launch(cfg)
}

// setBlocked is "Stop for good" (and its undo): no web start, and no start at login.
func (c *controller) setBlocked(blocked bool) error {
	cfg := c.config()
	cfg.WebStartBlocked = blocked
	if err := c.setConfig(cfg); err != nil {
		return err
	}
	if blocked {
		return c.stop()
	}
	return nil
}

func (c *controller) setAutoStop(min int) error {
	cfg := c.config()
	cfg.AutoStopMinutes = min
	return c.setConfig(cfg)
}

func (c *controller) setConfig(n Config) error {
	n.normalize()
	if err := n.validate(); err != nil {
		return err
	}
	c.actMu.Lock()
	defer c.actMu.Unlock()
	if c.needsPassword(n) {
		return errors.New("set a password first")
	}
	old := c.config()
	if err := writeJSON(c.p.config(), n); err != nil {
		return err
	}
	c.mu.Lock()
	c.cfg = n
	if old.AutoStopMinutes != n.AutoStopMinutes {
		c.idleSince = c.now()
	}
	f := c.onTailscale
	c.mu.Unlock()
	// Applies at the next login; a start or restart loads it at once.
	if err := c.writeArgs(n); err != nil {
		return err
	}
	if err := c.svc.writePlist(voxlPlist(n, c.p)); err != nil {
		return err
	}
	if f != nil && (old.Publish != n.Publish || old.Hostname != n.Hostname) {
		f(old, n)
	}
	if old.Auth != n.Auth || !slices.Equal(old.AllowedLogins, n.AllowedLogins) {
		c.dropViewers() // they have to pass the new rules
	}
	c.changed()
	return nil
}

// revert goes back to the last config voxl was seen working with. Access and Tailscale settings stay.
func (c *controller) revert() error {
	if _, err := os.Stat(c.p.good()); err != nil {
		return errors.New("there is no earlier working configuration")
	}
	g, err := loadConfig(c.p.good())
	if err != nil {
		return err
	}
	cur := c.config()
	g.Publish, g.Hostname, g.AllowedLogins, g.WebStartBlocked, g.Auth = cur.Publish, cur.Hostname, cur.AllowedLogins, cur.WebStartBlocked, cur.Auth
	return c.setConfig(g)
}

func (c *controller) setPassword(pw string) error {
	if err := c.kc.set(pw); err != nil {
		return err
	}
	c.mu.Lock()
	c.pw = ""
	c.mu.Unlock()
	c.changed()
	return nil
}

func (c *controller) setNode(name string) {
	name = strings.TrimSuffix(strings.ToLower(name), ".")
	c.mu.Lock()
	same := c.nodeName == name
	c.nodeName = name
	c.mu.Unlock()
	if !same && name != "" {
		if err := writeJSON(c.p.runtime(), runtimeState{NodeName: name}); err != nil {
			log.Printf("saving node name: %v", err)
		}
		if err := c.writeArgs(c.config()); err != nil { // the allowed host follows the name
			log.Printf("saving flags: %v", err)
		} else if c.svc.status().PID > 0 && !slices.Equal(c.runningArgs(), c.config().voxlArgs(name)) {
			// voxl started before the node had this name (e.g. before the first login) and would
			// refuse it; nobody can be viewing under the new name yet, so restart now.
			log.Printf("node is now %s: restarting voxl to allow it", name)
			if err := c.restart(false); err != nil {
				log.Printf("restart for new name: %v", err)
			}
		}
	}
}

func (c *controller) setTailscale(f func(*tailscaleState)) {
	c.mu.Lock()
	before := c.ts
	f(&c.ts)
	same := before == c.ts
	c.mu.Unlock()
	if !same {
		c.changed()
	}
}

// track follows one /ws connection; the returned request ends when dropViewers is called.
func (c *controller) track(r *http.Request) (*http.Request, func()) {
	ctx, cancel := context.WithCancel(r.Context())
	r2 := r.WithContext(ctx)
	c.mu.Lock()
	c.live[r2] = cancel
	c.mu.Unlock()
	c.viewer(1)
	return r2, func() {
		cancel()
		c.mu.Lock()
		delete(c.live, r2)
		c.mu.Unlock()
		c.viewer(-1)
	}
}

func (c *controller) dropViewers() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, cancel := range c.live {
		cancel()
	}
}

func (c *controller) viewer(delta int) {
	c.mu.Lock()
	c.conns += delta
	c.idleSince = c.now()
	c.mu.Unlock()
	c.changed()
}

// tick runs once a minute: it notices voxl starting or stopping on its own, and does the auto-stop.
func (c *controller) tick() {
	cfg := c.config()
	st := c.svc.status()
	if st.PID > 0 {
		c.watchExit(st.PID)
	}
	if st.PID == 0 || cfg.AutoStopMinutes == 0 {
		c.mu.Lock()
		c.idleSince = time.Time{}
		c.mu.Unlock()
		return
	}
	n := c.countViewers()
	now := c.now()
	c.mu.Lock()
	// An unanswered question is not "nobody is watching".
	if n != 0 || c.conns > 0 || c.idleSince.IsZero() {
		c.idleSince = now
	}
	idle := now.Sub(c.idleSince)
	c.mu.Unlock()
	if idle >= time.Duration(cfg.AutoStopMinutes)*time.Minute {
		log.Printf("no viewer for %d minutes: stopping voxl", cfg.AutoStopMinutes)
		if err := c.stop(); err != nil {
			log.Printf("auto-stop: %v", err)
		}
	}
}

func readTail(path string, max int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > max {
		_, _ = f.Seek(-max, io.SeekEnd)
	}
	b, _ := io.ReadAll(io.LimitReader(f, max))
	return string(b)
}

var tokenRE = regexp.MustCompile(`token=\S+`)

// readVoxlLog looks at the last voxl start in the log. Permissions are only what voxl reported then.
func readVoxlLog(s string) (screen, input, lastErr string) {
	screen, input = "unknown", "unknown"
	started := false
	for _, line := range strings.Split(s, "\n") {
		switch {
		case strings.Contains(line, "display 0: id "):
			started, screen, input, lastErr = true, "ok", "ok", ""
		case strings.Contains(line, "Screen Recording permission is missing"):
			screen = "missing"
		case strings.Contains(line, "Accessibility permission is missing"):
			input = "missing"
		}
		if strings.Contains(line, " ERROR ") || strings.Contains(line, "panicked") || strings.HasPrefix(line, "voxl-control:") {
			lastErr = strings.TrimSpace(line)
			if _, msg, ok := strings.Cut(lastErr, "] "); ok && strings.HasPrefix(lastErr, "[") {
				lastErr = msg
			}
			lastErr = tokenRE.ReplaceAllString(lastErr, "token=…")
		}
	}
	if !started {
		screen, input = "unknown", "unknown"
	}
	return
}

// writeArgs leaves voxl's flags (one per line) and the sign-in kind where voxl-start reads them.
func (c *controller) writeArgs(cfg Config) error {
	if err := writeFile(c.p.auth(), []byte(cfg.secretSource()+"\n"), 0o600); err != nil {
		return err
	}
	return writeFile(c.p.args(), []byte(strings.Join(cfg.voxlArgs(c.node()), "\n")+"\n"), 0o600)
}

func (c *controller) writeStart() error {
	if err := os.MkdirAll(filepath.Dir(c.p.start()), 0o755); err != nil {
		return err
	}
	return writeFile(c.p.start(), voxlStart, 0o755)
}
