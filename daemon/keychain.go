package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"strings"
	"time"
)

// The password is read and written through /usr/bin/security, so the item keeps one owner.
type keychain interface {
	get() (string, error)
	exists() bool
	set(pw string) error
}

type securityTool struct{ service string }

func account() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return os.Getenv("USER")
}

func (s securityTool) get() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/bin/security", "find-generic-password", "-a", account(), "-s", s.service, "-w").Output()
	if err != nil {
		return "", fmt.Errorf("no password in the Keychain (service %q)", s.service)
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

func (s securityTool) exists() bool {
	_, err := run(10*time.Second, "/usr/bin/security", "find-generic-password", "-a", account(), "-s", s.service)
	return err == nil
}

func checkPassword(pw string) error {
	if len(pw) < 12 {
		return errors.New("use at least 12 characters")
	}
	for _, r := range pw {
		if r < 0x21 || r > 0x7e || strings.ContainsRune(`"'\`, r) {
			return errors.New(`use plain letters, digits and symbols, without spaces, quotes or \`)
		}
	}
	return nil
}

// set passes the password on standard input, so it never shows up in ps.
func (s securityTool) set(pw string) error {
	if err := checkPassword(pw); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/security", "-i")
	cmd.Stdin = strings.NewReader(fmt.Sprintf("add-generic-password -U -a \"%s\" -s \"%s\" -w \"%s\"\n", account(), s.service, pw))
	if err := cmd.Run(); err != nil {
		return errors.New("the Keychain refused the password")
	}
	if got, err := s.get(); err != nil || got != pw {
		return errors.New("the Keychain did not store the password")
	}
	return nil
}
