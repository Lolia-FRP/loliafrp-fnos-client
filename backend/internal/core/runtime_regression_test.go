package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestOversizeProcessOutputDrainsBothStreams(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(root, "noisy")
	// The trap also exercises output written during shutdown, without a final newline.
	script := `#!/bin/sh
exec 3>&2
trap 'printf stdout-final; printf stderr-final >&3; exit 0' TERM
printf '%1048576s\nstdout-ready\n' ''
printf '%1048576s\nstderr-ready\n' '' >&2
while :; do sleep 30; done 2>/dev/null
`
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	r := New(context.Background(), root, binary, "", filepath.Join(root, "cache"))
	ctx, cancel := context.WithCancel(context.Background())
	i := &instance{status: Status{Name: "tunnel"}, cancel: cancel, done: make(chan struct{})}
	r.instances["100:tunnel"] = i
	go r.run(ctx, i, binary, t.TempDir(), nil)
	t.Cleanup(func() { cancel(); <-i.done })
	deadline := time.After(5 * time.Second)
	for {
		logs := r.Statuses("100")["tunnel"].Logs
		if slices.Contains(logs, "stdout-ready") && slices.Contains(logs, "stderr-ready") {
			break
		}
		select {
		case <-deadline:
			t.Fatal("child blocked or logs after an oversized line were lost")
		case <-time.After(10 * time.Millisecond):
		}
	}
	stop, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer stopCancel()
	if err := r.Stop(stop, "100", "tunnel"); err != nil {
		t.Fatal(err)
	}
	s := r.Statuses("100")["tunnel"]
	if s.State != "stopped" || !slices.Contains(s.Logs, "stdout-final") || !slices.Contains(s.Logs, "stderr-final") {
		t.Fatalf("missing stopped state or final partial lines: %s, %d lines", s.State, len(s.Logs))
	}
	long := strings.Repeat(" ", maxLogLine)
	var truncated int
	for _, line := range s.Logs {
		if len(line) > maxLogLine {
			t.Fatalf("retained %d bytes of an oversized line", len(line))
		}
		if line == long {
			truncated++
		}
	}
	if truncated != 2 {
		t.Fatalf("want one bounded line from each stream, got %d", truncated)
	}
}

func TestLogTruncationRedactsAcrossBoundary(t *testing.T) {
	const token = "sensitive-token"
	prefix := strings.Repeat("x", maxLogLine-3)
	i := &instance{}
	w := &logWriter{r: &Runtime{}, i: i, secrets: []string{token}, limit: maxLogLine + len(token)}
	for _, part := range []string{prefix + token[:3], token[3:] + strings.Repeat("z", maxLogLine), "\r\n\n", token + "\r\n"} {
		_, _ = w.Write([]byte(part))
	}
	if !slices.Equal(i.status.Logs, []string{prefix + "[re", "", "[redacted]"}) {
		t.Fatal("lost a line boundary or exposed part of a redacted token")
	}
}

func TestForgetUserSeparatesBindingsFromOrdinaryStops(t *testing.T) {
	root := t.TempDir()
	r := New(context.Background(), root, "", "", filepath.Join(root, "cache"))
	for _, uid := range []string{"100", "1000"} {
		for _, dir := range []string{filepath.Join(r.cache, uid, "stale"), filepath.Join(root, "runtime", uid, "stale")} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "private"), []byte(uid), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		done := make(chan struct{})
		close(done)
		r.instances[uid+":old"] = &instance{done: done, status: Status{Name: "old", State: "failed", Logs: []string{uid}}}
	}
	if err := r.StopUser(context.Background(), "100"); err != nil || !slices.Equal(r.Statuses("100")["old"].Logs, []string{"100"}) {
		t.Fatal("ordinary stop discarded process history", err)
	}
	if _, err := os.Stat(filepath.Join(r.cache, "100/stale/private")); err != nil {
		t.Fatal("ordinary stop discarded the certificate cache", err)
	}
	for _, uid := range []string{"", "..", "100/../1000"} {
		if err := r.ForgetUser(context.Background(), uid); err == nil {
			t.Fatalf("accepted invalid user %q", uid)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	active := &instance{done: make(chan struct{}), cancel: cancel, status: Status{Name: "live", State: "running"}}
	r.instances["100:live"] = active
	retired := make(chan error, 1)
	go func() { retired <- r.ForgetUser(context.Background(), "100") }()
	select {
	case <-ctx.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("active instance was not stopped")
	}
	if err := r.Start("100", "old", nil); !errors.Is(err, errForgettingUser) {
		t.Errorf("start was not gated during cleanup: %v", err)
	}
	close(active.done)
	if err := <-retired; err != nil {
		t.Fatal(err)
	}
	if len(r.Statuses("100")) != 0 || !slices.Equal(r.Statuses("1000")["old"].Logs, []string{"1000"}) {
		t.Fatal("account history was not isolated")
	}
	for _, base := range []string{r.cache, filepath.Join(root, "runtime")} {
		if _, err := os.Stat(filepath.Join(base, "100")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("old binding remains at %s: %v", base, err)
		}
		if _, err := os.Stat(filepath.Join(base, "1000/stale/private")); err != nil {
			t.Fatal("removed another user's files", err)
		}
	}
}
