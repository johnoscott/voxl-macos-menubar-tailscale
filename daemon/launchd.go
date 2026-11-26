package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const voxlLabel = "com.roundrect.voxl"

// service is what the controller needs from launchd. voxl is always started by launchd, never as a
// child process: macOS would then want Screen Recording for the controller instead of voxl.
type service interface {
	status() svcStatus
	start(plist []byte) error
	stop() error
	writePlist(plist []byte) error
}

type svcStatus struct {
	Loaded   bool
	PID      int
	LastExit string
}

type launchd struct{ p paths }

func domain() string { return fmt.Sprintf("gui/%d", os.Getuid()) }

func run(timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	return string(out), err
}

func launchctl(args ...string) (string, error) {
	return run(10*time.Second, "/bin/launchctl", args...)
}

func (l launchd) status() svcStatus {
	out, err := launchctl("print", domain()+"/"+voxlLabel)
	if err != nil {
		return svcStatus{}
	}
	return parsePrint(out)
}

func parsePrint(out string) svcStatus {
	s := svcStatus{Loaded: true}
	for _, line := range strings.Split(out, "\n") {
		// Only top-level fields (one tab); nested blocks have fields with the same names.
		if !strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "\t\t") {
			continue
		}
		k, v, ok := strings.Cut(strings.TrimSpace(line), " = ")
		if !ok {
			continue
		}
		switch k {
		case "pid":
			s.PID, _ = strconv.Atoi(v)
		case "last exit code":
			s.LastExit = v
		}
	}
	return s
}

func (l launchd) writePlist(plist []byte) error { return writeFile(l.p.plist(), plist, 0o644) }

// start reloads the job so plist changes apply, then runs it.
func (l launchd) start(plist []byte) error {
	if err := l.stop(); err != nil {
		return err
	}
	if err := l.writePlist(plist); err != nil {
		return err
	}
	var out string
	var err error
	for range 10 { // right after a bootout, bootstrap can fail for a moment
		if out, err = launchctl("bootstrap", domain(), l.p.plist()); err == nil {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if err != nil {
		return fmt.Errorf("launchctl bootstrap: %s", strings.TrimSpace(out))
	}
	if out, err := launchctl("kickstart", domain()+"/"+voxlLabel); err != nil {
		return fmt.Errorf("launchctl kickstart: %s", strings.TrimSpace(out))
	}
	return nil
}

// stop unloads the job: this also ends a crash loop. It is loaded again at the next start or login.
func (l launchd) stop() error {
	if !l.status().Loaded {
		return nil
	}
	out, err := launchctl("bootout", domain()+"/"+voxlLabel)
	for range 40 {
		if !l.status().Loaded {
			return nil
		}
		time.Sleep(150 * time.Millisecond)
	}
	return fmt.Errorf("voxl did not stop: %s %v", strings.TrimSpace(out), err)
}

func xmlText(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func voxlPlist(c Config, p paths) []byte {
	keep := ""
	if c.RestartOnCrash {
		keep = "  <key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>\n"
	}
	atLogin := "false"
	if c.StartAtLogin && !c.WebStartBlocked { // "Stop for good" also holds over a login
		atLogin = "true"
	}
	return []byte(fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<!-- Written by voxl-tsnet; change settings in Voxl Control. -->
<plist version="1.0"><dict>
  <key>Label</key><string>%s</string>
  <key>ProgramArguments</key><array><string>%s</string></array>
  <key>RunAtLoad</key><%s/>
%s  <key>ThrottleInterval</key><integer>10</integer>
  <key>LimitLoadToSessionType</key><string>Aqua</string>
  <key>ProcessType</key><string>Interactive</string>
  <key>StandardOutPath</key><string>%s</string>
  <key>StandardErrorPath</key><string>%s</string>
</dict></plist>
`, voxlLabel, xmlText(p.start()), atLogin, keep, xmlText(p.voxlLog()), xmlText(p.voxlLog())))
}
