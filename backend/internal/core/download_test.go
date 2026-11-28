package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestAtomicCorePublication(t *testing.T) {
	root := t.TempDir()
	managed := filepath.Join(root, "managed", "frpc")
	bundled := filepath.Join(root, "bundled", "frpc")
	newRuntime := func() *Runtime {
		return New(context.Background(), root, managed, bundled, root)
	}
	r := newRuntime()
	binary, err := os.ReadFile("/bin/true")
	if err != nil {
		t.Fatal(err)
	}
	payloads := map[string][]byte{}
	digest := func(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }
	for _, name := range []string{"bundled", "legacy", "first", "second", "third"} {
		payloads[name] = append(bytes.Clone(binary), name...)
	}
	seed := func(path, name string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, payloads[name], 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+".version", []byte(name+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(name string) {
		t.Helper()
		fresh := newRuntime()
		got := fresh.Info()
		if !got.Installed || got.Version != name || got.SHA256 != digest(payloads[name]) {
			t.Fatalf("reopened release = %+v; want matching binary and version for %s", got, name)
		}
	}
	seed(bundled, "bundled")
	check("bundled")
	seed(managed, "legacy")
	check("legacy")

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = w.Write(payloads[req.URL.Path[1:]])
	}))
	t.Cleanup(srv.Close)
	transport := http.DefaultTransport
	http.DefaultTransport = srv.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = transport })
	install := func(name string, report func(Progress)) error {
		d := Download{URL: srv.URL + "/" + name, Filename: "frpc", Tag: name, Checksum: digest(payloads[name])}
		return r.InstallWithProgress(context.Background(), d, report)
	}
	previous := "legacy"
	for _, name := range []string{"first", "second", "third"} {
		_, next := r.releaseSlots()
		// Fail metadata creation after the binary was extracted and validated.
		err := install(name, func(p Progress) {
			if p.Stage == "verifying" {
				if err := os.Mkdir(filepath.Join(next, "frpc.version"), 0o700); err != nil {
					t.Fatal(err)
				}
				check(previous)
			}
		})
		if err == nil {
			t.Fatal("installed a release without version metadata")
		}
		check(previous)
		if _, err := os.Lstat(next); !os.IsNotExist(err) {
			t.Fatalf("failed release left staging slot: %v", err)
		}
		if err := install(name, nil); err != nil {
			t.Fatal(err)
		}
		check(name)
		for _, path := range []string{filepath.Dir(managed), filepath.Dir(r.Binary())} {
			entries, err := os.ReadDir(path)
			if err != nil || len(entries) != 2 {
				t.Fatalf("unexpected files in %s: %v (%v)", path, entries, err)
			}
		}
		previous = name
	}
}
