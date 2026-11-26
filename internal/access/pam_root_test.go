// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

//go:build root && pam

package access

import (
	"os"
	"os/exec"
	"os/user"
	"strings"
	"testing"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/config"
)

// TestPAMLogin creates the throwaway local user amxtest, logs in through
// PAM and checks that a wrong password costs at least 2 s.
//
//	sudo -E go test -tags 'root pam' -run TestPAMLogin ./internal/access/
//
// The PAM service is "archmox" when /etc/pam.d/archmox exists, else
// "system-auth" (the archmox file only includes system-auth).
func TestPAMLogin(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	const name, pw = "amxtest", "Amx-test-Pw-91"
	if _, err := user.Lookup(name); err == nil {
		t.Fatalf("user %s already exists; remove it first", name)
	}
	run := func(stdin string, args ...string) {
		t.Helper()
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Stdin = strings.NewReader(stdin)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v: %s", args, err, out)
		}
	}
	run("", "useradd", "--no-create-home", "--shell", "/usr/bin/nologin", "--comment", "archmox PAM test", name)
	t.Cleanup(func() {
		_ = exec.Command("faillock", "--user", name, "--reset").Run()
		if out, err := exec.Command("userdel", name).CombinedOutput(); err != nil {
			t.Errorf("userdel %s: %v: %s", name, err, out)
		}
	})
	run(name+":"+pw+"\n", "chpasswd")

	service := "system-auth"
	if _, err := os.Stat("/etc/pam.d/archmox"); err == nil {
		service = "archmox"
	}
	e := newEnv(t, func(c *config.Config) { c.Auth.PAM.Service = service })
	e.m.SetPAM(pamAuthenticate)
	e.m.SetClock(time.Now)
	e.createUser(api.User{UserID: name + "@pam", Enable: true})

	tk := e.login(name+"@pam", pw)
	if tk.Username != name+"@pam" {
		t.Fatalf("ticket %+v", tk)
	}

	e.m.SetFailDelay(LoginFailureDelay)
	start := time.Now()
	rec := e.do(call{method: "POST", path: "/access/ticket", body: map[string]string{"username": name + "@pam", "password": "wrong"}, conn: proxy})
	if rec.Code != 401 {
		t.Fatalf("wrong password: %d %s", rec.Code, rec.Body)
	}
	if d := time.Since(start); d < 2*time.Second {
		t.Fatalf("failure answered after %v, want >= 2s", d)
	}
}
