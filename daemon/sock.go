package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

func logAction(who, what string, err error) {
	if err != nil {
		log.Printf("%s by %s: %v", what, who, err)
		return
	}
	log.Printf("%s by %s", what, who)
}

// listenSock opens the private socket for the menu bar app: folder 700, socket 600.
func listenSock(p paths) (net.Listener, error) {
	if c, err := net.DialTimeout("unix", p.sock(), time.Second); err == nil {
		c.Close()
		return nil, errors.New("another voxl-tsnet is already running")
	}
	if err := os.Remove(p.sock()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ln, err := net.Listen("unix", p.sock())
	if err != nil {
		return nil, err
	}
	return ln, os.Chmod(p.sock(), 0o600)
}

func sockHandler(c *controller, t *tsManager) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /state", func(w http.ResponseWriter, r *http.Request) { reply(w, c.state(), nil) })
	mux.HandleFunc("GET /config", func(w http.ResponseWriter, r *http.Request) { reply(w, c.config(), nil) })
	mux.HandleFunc("GET /events", func(w http.ResponseWriter, r *http.Request) {
		ch := c.subscribe()
		defer c.unsubscribe(ch)
		w.Header().Set("Content-Type", "application/x-ndjson")
		rc := http.NewResponseController(w)
		var last string
		for {
			b, _ := json.Marshal(c.state())
			if string(b) != last {
				last = string(b)
				if _, err := fmt.Fprintf(w, "%s\n", b); err != nil || rc.Flush() != nil {
					return
				}
			}
			select {
			case <-r.Context().Done():
				return
			case <-ch:
			}
			select { // voxl needs a moment to register a viewer; also merges bursts
			case <-r.Context().Done():
				return
			case <-time.After(300 * time.Millisecond):
			}
		}
	})
	post := func(path string, f func(r *http.Request) error) {
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
			err := f(r)
			logAction("the menu bar app", path, err)
			reply(w, map[string]bool{"ok": true}, err)
		})
	}
	post("/start", func(*http.Request) error { return c.start(false) })
	post("/stop", func(*http.Request) error { return c.stop() })
	post("/restart", func(*http.Request) error { return c.restart(false) })
	post("/stop-for-good", func(*http.Request) error { return c.setBlocked(true) })
	post("/allow-web", func(*http.Request) error { return c.setBlocked(false) })
	post("/revert", func(*http.Request) error { return c.revert() })
	post("/config", func(r *http.Request) error {
		n := c.config()
		d := json.NewDecoder(io.LimitReader(r.Body, 1<<16))
		d.DisallowUnknownFields()
		if err := d.Decode(&n); err != nil {
			return err
		}
		return c.setConfig(n)
	})
	post("/password", func(r *http.Request) error {
		var b struct {
			Password string `json:"password"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<12)).Decode(&b); err != nil {
			return errors.New("password missing")
		}
		return c.setPassword(b.Password)
	})
	mux.HandleFunc("POST /tailscale/login", func(w http.ResponseWriter, r *http.Request) {
		u, err := t.login(r.Context())
		reply(w, map[string]string{"url": u}, err)
	})
	post("/tailscale/logout", func(r *http.Request) error { return t.logout(r.Context()) })
	mux.HandleFunc("GET /peers", func(w http.ResponseWriter, r *http.Request) {
		ps, err := t.peers(r.Context())
		reply(w, ps, err)
	})
	mux.HandleFunc("GET /legacy", func(w http.ResponseWriter, r *http.Request) {
		u, err := legacyServe(c.config().Port)
		reply(w, map[string]string{"url": u}, err)
	})
	post("/legacy/remove", func(r *http.Request) error { return removeLegacy(c.config().Port) })
	return mux
}

const tailscaleCLI = "/usr/local/bin/tailscale"

// legacyServe finds a `tailscale serve` on this Mac's own name that points at voxl's port.
func legacyServe(port int) (string, error) {
	if _, err := os.Stat(tailscaleCLI); err != nil {
		return "", nil
	}
	out, err := run(10*time.Second, tailscaleCLI, "serve", "status", "--json")
	if err != nil {
		return "", errors.New("tailscale serve status failed")
	}
	return parseServe(out, port), nil
}

func parseServe(out string, port int) string {
	var s struct {
		Web map[string]struct {
			Handlers map[string]struct{ Proxy string }
		}
	}
	if json.Unmarshal([]byte(out), &s) != nil {
		return ""
	}
	for host, w := range s.Web {
		h, ok := w.Handlers["/"]
		// Only a lone "/" on 443, so removing it can't take anything else along.
		if ok && len(w.Handlers) == 1 && strings.HasSuffix(host, ":443") && h.Proxy == fmt.Sprintf("http://127.0.0.1:%d", port) {
			return "https://" + strings.TrimSuffix(host, ":443")
		}
	}
	return ""
}

func removeLegacy(port int) error {
	u, err := legacyServe(port)
	if err != nil {
		return err
	}
	if u == "" {
		return errors.New("there is no old address to remove")
	}
	if out, err := run(15*time.Second, tailscaleCLI, "serve", "--https=443", "off"); err != nil {
		return errors.New(strings.TrimSpace(out))
	}
	return nil
}

func serveSock(ctx context.Context, ln net.Listener, h http.Handler) {
	s := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}
	go func() { <-ctx.Done(); s.Close() }()
	if err := s.Serve(ln); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
}
