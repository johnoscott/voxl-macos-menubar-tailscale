package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httputil"
	"strings"
)

//go:embed control.html
var controlPage []byte

type identity func(ctx context.Context, remote string) (login string, ok bool)

// webHandler serves the tailnet side: /_voxl/ is the control page, everything else is voxl.
func webHandler(c *controller, who identity) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_voxl/{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(controlPage)
	})
	mux.HandleFunc("GET /_voxl/api/state", func(w http.ResponseWriter, r *http.Request) { reply(w, webState(c.state()), nil) })
	act := func(path string, f func(r *http.Request) error) {
		mux.HandleFunc("POST /_voxl/api/"+path, func(w http.ResponseWriter, r *http.Request) {
			login, _ := who(r.Context(), r.RemoteAddr)
			err := f(r)
			logAction(login, path, err)
			reply(w, webState(c.state()), err)
		})
	}
	act("start", func(*http.Request) error { return c.start(true) })
	act("stop", func(*http.Request) error { return c.stop() })
	act("restart", func(*http.Request) error { return c.restart(true) })
	act("autostop", func(r *http.Request) error {
		var b struct {
			Minutes *int `json:"minutes"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<10)).Decode(&b); err != nil || b.Minutes == nil {
			return errors.New("minutes missing")
		}
		return c.setAutoStop(*b.Minutes)
	})
	guarded := guard(c, who, mux)
	proxy := gate(c, who, voxlProxy(c))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_voxl" || strings.HasPrefix(r.URL.Path, "/_voxl/") {
			guarded.ServeHTTP(w, r)
			return
		}
		proxy.ServeHTTP(w, r)
	})
}

// webState drops what the web page has no use for.
func webState(s State) State {
	s.PID = 0
	s.Tailscale.AuthURL = ""
	return s
}

// guard runs before any control route: right host, own login, and no requests from other sites.
func guard(c *controller, who identity, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		node := c.node()
		if node == "" || !strings.EqualFold(r.Host, node) {
			http.Error(w, "wrong host", http.StatusForbidden)
			return
		}
		if _, ok := who(r.Context(), r.RemoteAddr); !ok {
			http.Error(w, "this Tailscale login may not control voxl", http.StatusForbidden)
			return
		}
		if r.Method != "GET" && r.Method != "HEAD" {
			if r.Header.Get("Origin") != "https://"+node || r.Header.Get("X-Voxl-Control") != "1" {
				http.Error(w, "request from another site", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// gate decides who reaches voxl itself. A tailnet name in the request proves nothing (any caller can
// write it); who proves it, because Tailscale ties the connection's address to a device and its owner.
func gate(c *controller, who identity, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		node := c.node()
		if node == "" || !strings.EqualFold(r.Host, node) {
			http.Error(w, "wrong host", http.StatusForbidden)
			return
		}
		if c.config().Auth != authPassword {
			if _, ok := who(r.Context(), r.RemoteAddr); !ok {
				http.Error(w, "this Tailscale login may not use voxl", http.StatusForbidden)
				return
			}
		}
		// Without a password, any page open on an allowed device could try to use its access.
		if !fromOwnPage(r, node) {
			http.Error(w, "request from another site", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// fromOwnPage refuses what other web pages send. Opening the address from a link is fine.
func fromOwnPage(r *http.Request, node string) bool {
	if o := r.Header.Get("Origin"); o != "" && o != "https://"+node {
		return false
	}
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "none", "same-origin":
		return true
	}
	return r.Method == "GET" && r.URL.Path == "/" &&
		r.Header.Get("Sec-Fetch-Mode") == "navigate" && r.Header.Get("Sec-Fetch-Dest") == "document"
}

func voxlProxy(c *controller) http.Handler {
	p := &httputil.ReverseProxy{
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(c.config().target())
			pr.Out.Host = pr.In.Host // voxl checks it against --allowed-hosts
			if c.config().Auth == authTailscale {
				// gate has checked the caller; sign in to voxl for them.
				pr.Out.Header.Set("Authorization", "Bearer "+c.password())
			}
		},
		ModifyResponse: func(r *http.Response) error {
			r.Header.Set("X-Frame-Options", "DENY") // no page may put the screen in a frame
			r.Header.Add("Content-Security-Policy", "frame-ancestors 'none'")
			if r.StatusCode == http.StatusUnauthorized && c.config().Auth == authTailscale {
				c.forgetPassword()
				r.Header.Del("WWW-Authenticate") // nobody here has a password to type
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Method == "GET" && r.URL.Path == "/" {
				w.Header().Set("Cache-Control", "no-store")
				http.Redirect(w, r, "/_voxl/", http.StatusFound)
				return
			}
			http.Error(w, "voxl is not running", http.StatusBadGateway)
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws" {
			var done func()
			r, done = c.track(r)
			defer done()
		}
		p.ServeHTTP(w, r)
	})
}

func reply(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, errBlocked) {
			code = http.StatusForbidden
		}
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	json.NewEncoder(w).Encode(v)
}
