package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"

	"github.com/gorilla/mux"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestAdminKeyWorksOnFirstRun(t *testing.T) {
	setupTestDB(t)

	user := initSchemaAndAdmin()
	if user.Key.String() == "00000000-0000-0000-0000-000000000000" {
		t.Fatal("expected admin user to receive an API key on first run")
	}

	if err := amw.Populate(); err != nil {
		t.Fatalf("populate admin key: %v", err)
	}

	if status := requestStatus(t, user.Key.String()); status != http.StatusOK {
		t.Fatalf("admin key on first run: got status %d, want %d", status, http.StatusOK)
	}
	if status := requestStatus(t, ""); status != http.StatusForbidden {
		t.Fatalf("missing key: got status %d, want %d", status, http.StatusForbidden)
	}
}

func TestCreatedAndDeletedUsersUpdateAuthWithoutRestart(t *testing.T) {
	setupTestDB(t)

	admin := initSchemaAndAdmin()
	if err := amw.Populate(); err != nil {
		t.Fatalf("populate admin key: %v", err)
	}

	body, err := json.Marshal([]User{{ID: "scanner"}})
	if err != nil {
		t.Fatal(err)
	}

	createReq := httptest.NewRequest(http.MethodPost, "/api/users", bytes.NewReader(body))
	createRec := httptest.NewRecorder()
	createUsers(createRec, createReq)

	var created []User
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created users: %v", err)
	}
	if len(created) != 1 || created[0].Key.String() == "00000000-0000-0000-0000-000000000000" {
		t.Fatalf("expected created user with API key, got %#v", created)
	}

	if status := requestStatus(t, created[0].Key.String()); status != http.StatusOK {
		t.Fatalf("newly created user key: got status %d, want %d", status, http.StatusOK)
	}

	deleteReq := httptest.NewRequest(http.MethodDelete, "/api/users/scanner", nil)
	deleteReq = mux.SetURLVars(deleteReq, map[string]string{"id": "scanner"})
	deleteRec := httptest.NewRecorder()
	deleteUser(deleteRec, deleteReq)

	if status := requestStatus(t, created[0].Key.String()); status != http.StatusForbidden {
		t.Fatalf("deleted user key: got status %d, want %d", status, http.StatusForbidden)
	}
	if status := requestStatus(t, admin.Key.String()); status != http.StatusOK {
		t.Fatalf("admin key after deleting another user: got status %d, want %d", status, http.StatusOK)
	}
}

func TestPopulateKeepsCacheOnDBError(t *testing.T) {
	setupTestDB(t)

	admin := initSchemaAndAdmin()
	if err := amw.Populate(); err != nil {
		t.Fatalf("populate admin key: %v", err)
	}

	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}

	if err := amw.Populate(); err == nil {
		t.Fatal("expected Populate to return the database read error")
	}
	if status := requestStatus(t, admin.Key.String()); status != http.StatusOK {
		t.Fatalf("admin key after failed refresh: got status %d, want %d", status, http.StatusOK)
	}
}

func TestConcurrentUserChangesKeepAuthCacheInSync(t *testing.T) {
	setupTestDB(t)

	admin := initSchemaAndAdmin()
	if err := amw.Populate(); err != nil {
		t.Fatalf("populate admin key: %v", err)
	}

	const n = 20
	keys := make([]string, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body, err := json.Marshal([]User{{ID: fmt.Sprintf("user-%d", i)}})
			if err != nil {
				t.Errorf("marshal user-%d: %v", i, err)
				return
			}
			req := httptest.NewRequest(http.MethodPost, "/api/users", bytes.NewReader(body))
			rec := httptest.NewRecorder()
			createUsers(rec, req)

			var created []User
			if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
				t.Errorf("decode created user-%d: %v", i, err)
				return
			}
			if len(created) != 1 {
				t.Errorf("expected one created user-%d, got %#v", i, created)
				return
			}
			keys[i] = created[0].Key.String()
		}(i)
	}
	wg.Wait()

	for i, key := range keys {
		if key == "" {
			t.Fatalf("user-%d was not created", i)
		}
		if status := requestStatus(t, key); status != http.StatusOK {
			t.Fatalf("created user-%d key: got status %d, want %d", i, status, http.StatusOK)
		}
	}

	wg = sync.WaitGroup{}
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodDelete, "/api/users/"+fmt.Sprintf("user-%d", i), nil)
			req = mux.SetURLVars(req, map[string]string{"id": fmt.Sprintf("user-%d", i)})
			deleteUser(httptest.NewRecorder(), req)
		}(i)
	}
	wg.Wait()

	for i, key := range keys {
		if status := requestStatus(t, key); status != http.StatusForbidden {
			t.Fatalf("deleted user-%d key: got status %d, want %d", i, status, http.StatusForbidden)
		}
	}
	if status := requestStatus(t, admin.Key.String()); status != http.StatusOK {
		t.Fatalf("admin key after concurrent deletes: got status %d, want %d", status, http.StatusOK)
	}
}

func setupTestDB(t *testing.T) {
	t.Helper()

	dsn := os.Getenv("HAKSTORE_TEST_DSN")
	if dsn == "" {
		dsn = "host=localhost user=postgres password=passw0rd dbname=hakstore_test port=5432 sslmode=disable timezone=UTC"
	}

	if db != nil {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	}

	var err error
	db, err = gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Skipf("postgres unavailable for auth tests: %v", err)
	}

	sqlDB, err := db.DB()
	if err != nil {
		t.Skipf("postgres unavailable for auth tests: %v", err)
	}
	if err := sqlDB.Ping(); err != nil {
		t.Skipf("postgres unavailable for auth tests: %v", err)
	}

	if err := db.Migrator().DropTable(&Vuln{}, &IP{}, &Subdomain{}, &RootDomain{}, &Program{}, &Platform{}, &User{}); err != nil {
		t.Fatalf("drop tables: %v", err)
	}

	amw = authenticationMiddleware{}
}

func requestStatus(t *testing.T, apiKey string) int {
	t.Helper()

	handler := amw.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/api/platforms", nil)
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec.Code
}
