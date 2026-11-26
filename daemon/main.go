// voxl-tsnet publishes voxl on its own tailnet node and controls it: a web page for the tailnet, and a
// private socket for the menu bar app. launchd starts voxl itself, through the voxl-start script.
package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	home, err := os.UserHomeDir()
	if err != nil {
		log.Fatal(err)
	}
	p, kc := paths{home}, securityTool{"voxl"}
	if len(os.Args) != 2 || os.Args[1] != "serve" {
		log.Fatal("usage: voxl-tsnet serve")
	}
	for _, d := range []string{p.dir(), p.tsDir()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			log.Fatal(err)
		}
		if err := os.Chmod(d, 0o700); err != nil {
			log.Fatal(err)
		}
	}
	c, err := newController(p, launchd{p}, kc)
	if err != nil {
		log.Fatal(err)
	}
	ln, err := listenSock(p)
	if err != nil {
		log.Fatal(err)
	}
	if _, err := os.Stat(p.config()); err != nil { // first run: write the defaults down
		if err := writeJSON(p.config(), c.config()); err != nil {
			log.Fatal(err)
		}
	}
	if err := c.writeStart(); err != nil {
		log.Fatal(err)
	}
	if err := c.writeArgs(c.config()); err != nil {
		log.Fatal(err)
	}
	if err := c.svc.writePlist(voxlPlist(c.config(), p)); err != nil {
		log.Fatal(err)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	t := &tsManager{c: c, handler: func(t *tsManager) http.Handler { return webHandler(c, t.allowed) }}
	c.onTailscale = t.apply
	if c.config().Publish {
		t.start()
	}
	go serveSock(ctx, ln, sockHandler(c, t))
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			t.stop()
			os.Remove(p.sock())
			return
		case <-tick.C:
			c.tick()
		}
	}
}
