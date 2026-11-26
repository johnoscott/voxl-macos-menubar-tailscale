package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/ipn"
	"tailscale.com/tsnet"
)

// tsManager owns the tailnet node. The node listens on port 443 only; tsnet rejects everything else.
type tsManager struct {
	c       *controller
	handler func(*tsManager) http.Handler

	applyMu sync.Mutex // one change at a time

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
	lc     *local.Client
}

func (t *tsManager) start() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.cancel, t.done = cancel, make(chan struct{})
	go t.loop(ctx, t.done, t.c.config().Hostname)
}

func (t *tsManager) stop() {
	t.mu.Lock()
	cancel, done := t.cancel, t.done
	t.cancel, t.lc = nil, nil
	t.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
	t.c.setTailscale(func(s *tailscaleState) { *s = tailscaleState{State: "off"} })
}

// apply follows a config change; it runs in the background because it can take seconds.
func (t *tsManager) apply(old, new Config) {
	go func() {
		t.applyMu.Lock()
		defer t.applyMu.Unlock()
		t.stop()
		if t.c.config().Publish {
			t.start()
		}
	}()
}

func (t *tsManager) client() *local.Client {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.lc
}

func (t *tsManager) loop(ctx context.Context, done chan struct{}, hostname string) {
	defer close(done)
	for ctx.Err() == nil {
		err := t.session(ctx, hostname)
		if ctx.Err() != nil {
			return
		}
		log.Printf("tailscale: %v", err)
		t.c.setTailscale(func(s *tailscaleState) { s.State, s.Error = "error", err.Error() })
		select {
		case <-ctx.Done():
		case <-time.After(30 * time.Second):
		}
	}
}

func (t *tsManager) session(ctx context.Context, hostname string) error {
	t.c.setTailscale(func(s *tailscaleState) { *s = tailscaleState{State: "starting"} })
	srv := &tsnet.Server{Hostname: hostname, Dir: t.c.p.tsDir(), UserLogf: func(f string, a ...any) {
		// The login link is shown in the app; tsnet would repeat it here every 5 s.
		if !strings.Contains(f, "To start this tsnet server") {
			log.Printf(f, a...)
		}
	}}
	if err := srv.Start(); err != nil {
		srv.Close()
		return err
	}
	defer srv.Close()
	lc, err := srv.LocalClient()
	if err != nil {
		return err
	}
	t.mu.Lock()
	t.lc = lc
	t.mu.Unlock()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go t.watch(ctx, lc)
	if _, err := srv.Up(ctx); err != nil {
		return err
	}
	// Plain listener plus the node's own certificate: TLS errors then show up per connection.
	doms := srv.CertDomains()
	if len(doms) == 0 {
		return errors.New("HTTPS certificates are off for this tailnet (admin console → DNS)")
	}
	ln, err := srv.ListenTLS("tcp", ":443")
	if err != nil {
		return err
	}
	defer ln.Close()
	t.refresh(ctx, lc)
	log.Printf("serving https://%s", t.c.node())
	go func() { // fetch the certificate now, so the first visitor doesn't wait
		cctx, ccancel := context.WithTimeout(ctx, 2*time.Minute)
		defer ccancel()
		if _, _, err := lc.CertPair(cctx, doms[0]); err != nil && ctx.Err() == nil {
			log.Printf("certificate: %v", err)
			t.c.setTailscale(func(s *tailscaleState) { s.Error = "certificate: " + err.Error() })
		}
	}()
	hs := &http.Server{
		Handler: t.handler(t), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	go func() { <-ctx.Done(); hs.Close() }()
	return hs.Serve(ln)
}

func (t *tsManager) watch(ctx context.Context, lc *local.Client) {
	for ctx.Err() == nil {
		w, err := lc.WatchIPNBus(ctx, ipn.NotifyInitialState)
		if err == nil {
			for {
				n, err := w.Next()
				if err != nil {
					break
				}
				if n.BrowseToURL != nil || n.State != nil || n.SelfChange != nil {
					t.refresh(ctx, lc)
				}
			}
			w.Close()
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
}

func (t *tsManager) refresh(ctx context.Context, lc *local.Client) {
	st, err := lc.StatusWithoutPeers(ctx)
	if err != nil || ctx.Err() != nil {
		return
	}
	n := tailscaleState{AuthURL: st.AuthURL}
	switch st.BackendState {
	case "Running":
		n.State, n.AuthURL = "running", ""
	case "NeedsLogin":
		n.State = "needs-login"
	case "NeedsMachineAuth":
		n.State = "needs-approval"
	default:
		n.State = "starting"
	}
	if st.Self != nil && n.State == "running" {
		n.Name = strings.TrimSuffix(st.Self.DNSName, ".")
		if n.Name != "" {
			n.URL = "https://" + n.Name
			t.c.setNode(n.Name)
		}
		if st.Self.KeyExpiry != nil {
			n.KeyExpiry = st.Self.KeyExpiry.UTC().Format(time.RFC3339)
		}
		if u, ok := st.User[st.Self.UserID]; ok {
			n.Login = u.LoginName
		}
	}
	t.c.setTailscale(func(s *tailscaleState) {
		if n.State == s.State {
			n.Error = s.Error
		}
		*s = n
	})
}

// login returns the link to open; the node keeps waiting until it has been used.
func (t *tsManager) login(ctx context.Context) (string, error) {
	lc := t.client()
	if lc == nil {
		return "", errors.New("turn on Publish on Tailscale first")
	}
	st, err := lc.StatusWithoutPeers(ctx)
	if err != nil {
		return "", err
	}
	if st.BackendState == "Running" {
		return "", errors.New("already connected")
	}
	if st.AuthURL == "" {
		if err := lc.StartLoginInteractive(ctx); err != nil {
			return "", err
		}
	}
	for range 40 {
		if st, err = lc.StatusWithoutPeers(ctx); err == nil && st.AuthURL != "" {
			return st.AuthURL, nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return "", errors.New("Tailscale gave no login link")
}

func (t *tsManager) logout(ctx context.Context) error {
	lc := t.client()
	if lc == nil {
		return errors.New("not connected")
	}
	if err := lc.Logout(ctx); err != nil {
		return err
	}
	t.apply(Config{}, Config{})
	return nil
}

// allowed says whether the caller may use the control page (and, by Auth, the screen): this node's own user, or a listed login.
// Tagged devices never may.
func (t *tsManager) allowed(ctx context.Context, remote string) (string, bool) {
	lc := t.client()
	if lc == nil {
		return "", false
	}
	who, err := lc.WhoIs(ctx, remote)
	if err != nil || who.Node == nil || who.UserProfile == nil {
		return "", false
	}
	st, err := lc.StatusWithoutPeers(ctx)
	if err != nil || st.Self == nil {
		return "", false
	}
	return who.UserProfile.LoginName, mayControl(who.Node.IsTagged(), int64(who.Node.User), int64(st.Self.UserID),
		who.UserProfile.LoginName, t.c.config().AllowedLogins)
}

func mayControl(tagged bool, user, self int64, login string, extra []string) bool {
	if tagged || user == 0 {
		return false
	}
	if user == self {
		return true
	}
	for _, l := range extra {
		if l != "" && strings.EqualFold(l, login) {
			return true
		}
	}
	return false
}

// peer is another Voxl Control node on the tailnet, for the app's Connect menu.
type peer struct {
	Name   string `json:"name"` // full DNS name, no trailing dot
	URL    string `json:"url"`
	Online bool   `json:"online"`
	OS     string `json:"os"`
}

// isVoxlNode says whether a tailnet host name looks like a Voxl Control node ("voxl" or "voxl-…").
func isVoxlNode(host string) bool {
	host = strings.ToLower(host)
	return host == "voxl" || strings.HasPrefix(host, "voxl-")
}

// peers lists the other voxl nodes this node can see, online first, then by name.
func (t *tsManager) peers(ctx context.Context) ([]peer, error) {
	lc := t.client()
	if lc == nil {
		return nil, errors.New("not published on Tailscale")
	}
	st, err := lc.Status(ctx)
	if err != nil {
		return nil, err
	}
	out := []peer{}
	for _, p := range st.Peer {
		name := strings.TrimSuffix(p.DNSName, ".")
		label, _, _ := strings.Cut(name, ".")
		if name == "" || !isVoxlNode(label) {
			continue
		}
		out = append(out, peer{Name: name, URL: "https://" + name, Online: p.Online, OS: p.OS})
	}
	slices.SortFunc(out, func(a, b peer) int {
		if a.Online != b.Online {
			if a.Online {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}
