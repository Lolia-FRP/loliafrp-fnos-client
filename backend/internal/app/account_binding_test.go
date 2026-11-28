package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/LoliaFRP/loliafrp-fnos/backend/internal/repository"
)

func TestDeviceGrantRespectsAccountIdentity(t *testing.T) {
	for _, tc := range []struct {
		name      string
		oldID     int
		username  string
		oldStatus int // Profile response using the old token if the ID is unknown.
		keep      bool
	}{
		{"same ID after username change", 1, "old-name", 0, true},
		{"different ID with same username", 2, "lolia", 0, false},
		{"unknown ID verified by old token", 0, "old-name", 200, true},
		{"unknown ID with rejected old token", 0, "lolia", 401, false},
		{"temporary failure verifying old token", 0, "lolia", 503, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const uid = "1000"
			ctx := context.Background()
			s := newSetupFixture(t, true, false, false).service
			s.workers.Wait() // Finish boot restoration before seeding the previous binding.
			h := s.Handler()
			old := repository.Credentials{AccessToken: "old-token", ExpiresAt: time.Now().Add(time.Hour).Unix()}
			var err error
			if tc.oldID == 0 {
				profiles := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/user/info" {
						t.Errorf("unexpected profile path: %s", r.URL.Path)
					}
					if r.Header.Get("Authorization") == "Bearer old-token" && tc.oldStatus != 200 {
						w.WriteHeader(tc.oldStatus)
						fmt.Fprintf(w, `{"code":%d}`, tc.oldStatus)
						return
					}
					fmt.Fprint(w, `{"code":200,"data":{"id":1,"username":"lolia"}}`)
				}))
				t.Cleanup(profiles.Close)
				s.api.Base = profiles.URL
				err = s.store.SaveCredentials(ctx, uid, tc.username, old)
			} else {
				err = s.store.ReplaceAccount(ctx, uid, tc.oldID, tc.username, old)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := s.store.SetAutoStart(ctx, uid, "tunnel", true); err != nil {
				t.Fatal(err)
			}
			if err := s.store.SetBootAutoStart(ctx, uid, true); err != nil {
				t.Fatal(err)
			}
			if err := s.core.Start(uid, "tunnel", []byte("serverAddr='example.com'\nserverPort=7000\n")); err != nil {
				t.Fatal(err)
			}
			if w := call(h, "POST", "/auth/login", uid, "false", `{}`); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			s.mu.Lock()
			s.pending[uid].Next = time.Time{}
			s.mu.Unlock()
			w := call(h, "POST", "/auth/login/poll", uid, "false", `{}`)
			wantID, wantAccess := 1, "account-token"
			if tc.oldStatus == 503 {
				wantID, wantAccess = 0, old.AccessToken
				if w.Code != 503 {
					t.Fatalf("temporary identity check failure: %d %s", w.Code, w.Body.String())
				}
			} else if w.Code != 200 || !strings.Contains(w.Body.String(), `"authenticated"`) {
				t.Fatal(w.Body.String())
			}
			if id, err := s.store.AccountID(ctx, uid); err != nil || id != wantID {
				t.Fatalf("binding ID = %d, %v; want %d", id, err, wantID)
			}
			if c, err := s.store.Credentials(ctx, uid); err != nil || c.AccessToken != wantAccess {
				t.Fatalf("incorrect stored credentials after grant, error: %v", err)
			}
			if boot, err := s.store.BootAutoStart(ctx, uid); err != nil || boot != tc.keep {
				t.Fatalf("boot preference = %v, %v; want %v", boot, err, tc.keep)
			}
			if prefs, err := s.store.Preferences(ctx, uid); err != nil || prefs["tunnel"] != tc.keep {
				t.Fatalf("tunnel preferences = %v, %v; keep=%v", prefs, err, tc.keep)
			}
			status, exists := s.core.Statuses(uid)["tunnel"]
			if exists != tc.keep || status.State == "stopped" || status.State == "stopping" {
				t.Fatalf("after reauthorization: instance exists=%v state=%q; keep=%v", exists, status.State, tc.keep)
			}
			if tc.oldID == 1 {
				// A stopped tunnel still has a status/log record until unbinding.
				if err := s.core.Stop(ctx, uid, "tunnel"); err != nil {
					t.Fatal(err)
				}
				if w := call(h, "POST", "/auth/logout", uid, "false", `{}`); w.Code != 200 {
					t.Fatal(w.Body.String())
				}
				if states := s.core.Statuses(uid); len(states) != 0 {
					t.Fatalf("logout retained process history: %v", states)
				}
				if id, err := s.store.AccountID(ctx, uid); err != nil || id != 0 {
					t.Fatalf("logout retained account ID: %d, %v", id, err)
				}
			}
		})
	}
}

func TestSessionBackfillsLegacyAccountID(t *testing.T) {
	s := newSetupFixture(t, true, false, false).service
	authorizeFixture(t, s, "1000")
	w := call(s.Handler(), "GET", "/session", "1000", "false", `{}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"authenticated":true`) {
		t.Fatal(w.Body.String())
	}
	if id, err := s.store.AccountID(context.Background(), "1000"); err != nil || id != 1 {
		t.Fatalf("session did not record verified account ID: %d, %v", id, err)
	}
}
