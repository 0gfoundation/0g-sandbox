package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
	"go.uber.org/zap"
)

func startBrokerOfKind(t *testing.T, dbPath, accountURL, fakePath string) (*brokerApp, error) {
	t.Helper()
	env := mockEnv(t)
	env["DB_PATH"] = dbPath
	env["ACCOUNT_URL"] = accountURL
	if fakePath != "" {
		env["ACCOUNT_FAKE_FILE"] = fakePath
	} else if accountURL == "" {
		env["ACCOUNT_FAKE_FILE"] = accountFakeFile(t)
	}
	getenv := withEnv(t, env)
	return startupBroker(context.Background(), zap.NewNop(), getenv)
}

func wantStoreOpen(t *testing.T, dbPath string) {
	t.Helper()
	if _, err := os.Stat(dbPath + "-wal"); err != nil {
		t.Fatalf("the store of %s is not open: %v", dbPath, err)
	}
}

func wantStoreClosed(t *testing.T, dbPath string) {
	t.Helper()
	if _, err := os.Stat(dbPath + "-wal"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the store of %s is left open (-wal: %v)", dbPath, err)
	}
}

func oldDatabase(t *testing.T, orders bool) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "old.db")
	s, err := acctbroker.OpenSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	if orders {
		now := time.Now().Unix()
		o := &acctbroker.Order{ID: "ord-old", ProviderAppID: "prov-1", SandboxID: "sbx-old",
			AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "k-1", CPU: 1, MemGB: 1, DiskGB: 1,
			State: acctbroker.OrderOpen, CreatedAt: now, UpdatedAt: now, OpenedAt: now}
		if err := s.CreateOrder(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`DROP TABLE IF EXISTS account_kind`); err != nil {
		t.Fatal(err)
	}
	return dbPath
}

func kindStoreWith(t *testing.T, path, kind, trigger string) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), path)
	s, err := acctbroker.OpenSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS account_kind (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	kind TEXT NOT NULL
)`); err != nil {
		t.Fatal(err)
	}
	if kind != "" {
		if _, err := db.Exec(`INSERT INTO account_kind (id, kind) VALUES (1, ?)`, kind); err != nil {
			t.Fatal(err)
		}
	}
	if trigger != "" {
		if _, err := db.Exec(trigger); err != nil {
			t.Fatal(err)
		}
	}
	return dbPath
}

func urlRefusal(dbPath string) string {
	return fmt.Sprintf("ACCOUNT_URL is set, but the database %s was used with the stand-in (ACCOUNT_FAKE_FILE): its orders and charges name accounts that do not exist there. Point DB_PATH at a new file.", dbPath)
}

func fakeRefusal(dbPath string) string {
	return fmt.Sprintf("ACCOUNT_FAKE_FILE is set, but the database %s belongs to a real account service: the stand-in would settle its customers' charges. Point DB_PATH at a new file, or set ACCOUNT_URL.", dbPath)
}

func TestTheDatabaseBelongsToOneKindOfAccountService(t *testing.T) {
	cases := []struct {
		name string
		url  string
	}{
		{"the stand-in", ""},
		{"the real service", "https://account.example"},
	}
	t.Run("a new database takes the kind of this start", func(t *testing.T) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				db := filepath.Join(t.TempDir(), "db.sqlite")
				app, err := startBrokerOfKind(t, db, tc.url, "")
				if err != nil {
					t.Fatalf("first start: %v", err)
				}
				wantStoreOpen(t, db)
				if err := app.CloseStores(); err != nil {
					t.Fatal(err)
				}
				app, err = startBrokerOfKind(t, db, tc.url, "")
				if err != nil {
					t.Fatalf("start again with the same kind: %v", err)
				}
				if err := app.CloseStores(); err != nil {
					t.Fatal(err)
				}
			})
		}
	})
	t.Run("each with the other is refused, the store closed, nobody asked", func(t *testing.T) {
		t.Run("of the stand-in with ACCOUNT_URL", func(t *testing.T) {
			var asked int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt64(&asked, 1)
				w.WriteHeader(503)
			}))
			defer srv.Close()
			db := filepath.Join(t.TempDir(), "db.sqlite")
			app, err := startBrokerOfKind(t, db, "", "")
			if err != nil {
				t.Fatalf("stand-in start: %v", err)
			}
			if err := app.CloseStores(); err != nil {
				t.Fatal(err)
			}
			_, err = startBrokerOfKind(t, db, srv.URL, "")
			if err == nil {
				t.Fatal("startup with the other kind passed")
			}
			if err.Error() != urlRefusal(db) {
				t.Fatalf("refusal %q, want %q", err.Error(), urlRefusal(db))
			}
			wantStoreClosed(t, db)
			if n := atomic.LoadInt64(&asked); n != 0 {
				t.Fatalf("the refused start asked the account service %d times", n)
			}
		})
		t.Run("of the real service with ACCOUNT_FAKE_FILE", func(t *testing.T) {
			db := filepath.Join(t.TempDir(), "db.sqlite")
			app, err := startBrokerOfKind(t, db, "https://account.example", "")
			if err != nil {
				t.Fatalf("real service start: %v", err)
			}
			if err := app.CloseStores(); err != nil {
				t.Fatal(err)
			}
			_, err = startBrokerOfKind(t, db, "", filepath.Join(t.TempDir(), "gone.json"))
			if err == nil {
				t.Fatal("startup with the other kind passed")
			}
			if err.Error() != fakeRefusal(db) {
				t.Fatalf("refusal %q, want %q", err.Error(), fakeRefusal(db))
			}
			wantStoreClosed(t, db)
		})
	})
	t.Run("an old database with orders belonged to the stand-in", func(t *testing.T) {
		t.Run("refused with ACCOUNT_URL", func(t *testing.T) {
			db := oldDatabase(t, true)
			_, err := startBrokerOfKind(t, db, "https://account.example", "")
			if err == nil {
				t.Fatal("an old stand-in database started with the real service")
			}
			if err.Error() != urlRefusal(db) {
				t.Fatalf("refusal %q, want %q", err.Error(), urlRefusal(db))
			}
			wantStoreClosed(t, db)
		})
		t.Run("written down with ACCOUNT_FAKE_FILE", func(t *testing.T) {
			db := oldDatabase(t, true)
			app, err := startBrokerOfKind(t, db, "", "")
			if err != nil {
				t.Fatalf("old database with the stand-in: %v", err)
			}
			if err := app.CloseStores(); err != nil {
				t.Fatal(err)
			}
			_, err = startBrokerOfKind(t, db, "https://account.example", "")
			if err == nil || err.Error() != urlRefusal(db) {
				t.Fatalf("the old kind was not written down: %v", err)
			}
			wantStoreClosed(t, db)
		})
	})
	t.Run("an old database without orders takes the kind of this start", func(t *testing.T) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				db := oldDatabase(t, false)
				app, err := startBrokerOfKind(t, db, tc.url, "")
				if err != nil {
					t.Fatalf("old empty database with %s: %v", tc.name, err)
				}
				if err := app.CloseStores(); err != nil {
					t.Fatal(err)
				}
				other := "https://account.example"
				if tc.url != "" {
					other = ""
				}
				_, err = startBrokerOfKind(t, db, other, "")
				want := fakeRefusal(db)
				if tc.url == "" {
					want = urlRefusal(db)
				}
				if err == nil || err.Error() != want {
					t.Fatalf("the kind was not written down: %v (want %q)", err, want)
				}
				wantStoreClosed(t, db)
			})
		}
	})
	t.Run("a start whose kind cannot be written ends with that error", func(t *testing.T) {
		db := kindStoreWith(t, "unwritable.db", "",
			`CREATE TRIGGER refuse_kind_write BEFORE INSERT ON account_kind
			BEGIN SELECT RAISE(ABORT, 'the kind cannot be written'); END`)
		_, err := startBrokerOfKind(t, db, "", "")
		if err == nil {
			t.Fatal("a start that could not write its kind went on without knowing it")
		}
		wantStoreClosed(t, db)
	})
	t.Run("a kind the broker does not know ends the start", func(t *testing.T) {
		db := kindStoreWith(t, "strange.db", "cheese", "")
		_, err := startBrokerOfKind(t, db, "https://account.example", "")
		if err == nil || !strings.Contains(err.Error(), `"cheese"`) {
			t.Fatalf("a kind nobody knows ended the start with %v, want the word itself", err)
		}
		wantStoreClosed(t, db)
	})
	t.Run("the address of the service is not part of the kind", func(t *testing.T) {
		db := filepath.Join(t.TempDir(), "db.sqlite")
		app, err := startBrokerOfKind(t, db, "https://first.example", "")
		if err != nil {
			t.Fatalf("first host: %v", err)
		}
		if err := app.CloseStores(); err != nil {
			t.Fatal(err)
		}
		app, err = startBrokerOfKind(t, db, "https://second.example", "")
		if err != nil {
			t.Fatalf("the service moved to another host: %v", err)
		}
		if err := app.CloseStores(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("a start of the other kind while one runs refuses", func(t *testing.T) {
		db := filepath.Join(t.TempDir(), "db.sqlite")
		app, err := startBrokerOfKind(t, db, "https://account.example", "")
		if err != nil {
			t.Fatalf("first start: %v", err)
		}
		defer app.CloseStores()
		_, err = startBrokerOfKind(t, db, "", "")
		if err == nil || err.Error() != fakeRefusal(db) {
			t.Fatalf("a second start of the other kind: %v", err)
		}
	})
}
