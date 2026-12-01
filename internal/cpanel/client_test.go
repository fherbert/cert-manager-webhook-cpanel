package cpanel

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

func TestNewClient(t *testing.T) {
	cfg := Config{
		Endpoint: "https://cpanel.example.com:2083",
		Username: "testuser",
		Token:    "testtoken",
	}

	client := NewClient(cfg)

	if client.endpoint != "https://cpanel.example.com:2083" {
		t.Errorf("expected endpoint %s, got %s", cfg.Endpoint, client.endpoint)
	}
	if client.username != cfg.Username {
		t.Errorf("expected username %s, got %s", cfg.Username, client.username)
	}
	if client.token != cfg.Token {
		t.Errorf("expected token %s, got %s", cfg.Token, client.token)
	}
}

func TestAddTXTRecord(t *testing.T) {
	callCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/execute/DNS/parse_zone" {
			callCount++
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			// Serial 2024030401 in base64 is "MjAyNDAzMDQwMQ=="
			if callCount == 1 {
				// First call: check for existing records - return empty (no existing TXT records)
				w.Write([]byte(`{"status":1,"errors":null,"messages":null,"warnings":null,"metadata":{},"data":[{"record_type":"SOA","data_b64":["bnMxLmV4YW1wbGUuY29tLg==","YWRtaW5AZXhhbXBsZS5jb20u","MjAyNDAzMDQwMQ==","3600","1800","1209600","86400"]}]}`))
			} else {
				// Second call: get serial for adding record
				w.Write([]byte(`{"status":1,"errors":null,"messages":null,"warnings":null,"metadata":{},"data":[{"record_type":"SOA","data_b64":["bnMxLmV4YW1wbGUuY29tLg==","YWRtaW5AZXhhbXBsZS5jb20u","MjAyNDAzMDQwMQ==","3600","1800","1209600","86400"]}]}`))
			}
			return
		}

		if r.URL.Path == "/execute/DNS/mass_edit_zone" {
			auth := r.Header.Get("Authorization")
			if auth != "cpanel testuser:testtoken" {
				t.Errorf("unexpected auth header: %s", auth)
			}

			query := r.URL.Query()
			if query.Get("zone") != "example.com" {
				t.Errorf("unexpected zone: %s", query.Get("zone"))
			}
			if query.Get("serial") != "2024030401" {
				t.Errorf("unexpected serial: %s", query.Get("serial"))
			}
			if query.Get("add") == "" {
				t.Error("expected add parameter")
			}

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"status":1,"errors":null,"messages":null,"warnings":null,"metadata":{}}`))
			return
		}

		t.Errorf("unexpected path: %s", r.URL.Path)
	}))
	defer server.Close()

	client := NewClient(Config{
		Endpoint: server.URL,
		Username: "testuser",
		Token:    "testtoken",
	})

	err := client.AddTXTRecord("example.com", "_acme-challenge.example.com", "test-token", 300)
	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestAddTXTRecordIdempotent(t *testing.T) {
	massEditCalled := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/execute/DNS/parse_zone" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			// Return existing TXT record with the same value
			w.Write([]byte(`{"status":1,"errors":null,"messages":null,"warnings":null,"metadata":{},"data":[{"record_type":"SOA","data_b64":["bnMxLmV4YW1wbGUuY29tLg==","YWRtaW5AZXhhbXBsZS5jb20u","MjAyNDAzMDQwMQ==","3600","1800","1209600","86400"]},{"line_index":5,"dname":"_acme-challenge.example.com","record_type":"TXT","txtdata":"test-token","data":["test-token"]}]}`))
			return
		}

		if r.URL.Path == "/execute/DNS/mass_edit_zone" {
			massEditCalled = true
			t.Error("mass_edit_zone should not be called when record already exists")
			return
		}

		t.Errorf("unexpected path: %s", r.URL.Path)
	}))
	defer server.Close()

	client := NewClient(Config{
		Endpoint: server.URL,
		Username: "testuser",
		Token:    "testtoken",
	})

	// Add the same record twice - second call should be idempotent
	err := client.AddTXTRecord("example.com", "_acme-challenge.example.com", "test-token", 300)
	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}

	if massEditCalled {
		t.Error("mass_edit_zone was called when it shouldn't have been")
	}
}

func TestDeleteTXTRecord(t *testing.T) {
	var removed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/execute/DNS/parse_zone" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"status":1,"errors":null,"messages":null,"warnings":null,"metadata":{},"data":[{"record_type":"SOA","data_b64":["bnMxLmV4YW1wbGUuY29tLg==","YWRtaW5AZXhhbXBsZS5jb20u","MjAyNDAzMDQwMQ==","3600","1800","1209600","86400"]},{"line_index":5,"dname":"_acme-challenge.example.com","record_type":"TXT","data":["test-token"]}]}`))
			return
		}

		if r.URL.Path == "/execute/DNS/mass_edit_zone" {
			removed.Store(true)
			query := r.URL.Query()
			if query.Get("zone") != "example.com" {
				t.Errorf("unexpected zone: %s", query.Get("zone"))
			}
			if query.Get("serial") != "2024030401" {
				t.Errorf("unexpected serial: %s", query.Get("serial"))
			}
			if query.Get("remove") != "5" {
				t.Errorf("unexpected remove: %s", query.Get("remove"))
			}

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"status":1,"errors":null,"messages":null,"warnings":null,"metadata":{}}`))
			return
		}

		t.Errorf("unexpected path: %s", r.URL.Path)
	}))
	defer server.Close()

	client := NewClient(Config{
		Endpoint: server.URL,
		Username: "testuser",
		Token:    "testtoken",
	})

	err := client.DeleteTXTRecord("example.com", "_acme-challenge.example.com", "test-token")
	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if !removed.Load() {
		t.Error("expected mass_edit_zone to be called")
	}
}

func TestTXTRecordLifecycle(t *testing.T) {
	var edits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("zone") != "example.com" {
			t.Errorf("unexpected zone: %s", query.Get("zone"))
		}

		switch r.URL.Path {
		case "/execute/DNS/parse_zone":
			records := []string{
				`{"record_type":"SOA","data_b64":["bnM=","YWRtaW4=","MjAyNDAzMDQwMQ=="]}`,
				`{"line_index":6,"record_type":"TXT","dname_b64":"X2FjbWUtY2hhbGxlbmdl","data_b64":["b3RoZXItdG9rZW4="]}`,
				`{"line_index":7,"record_type":"TXT","dname_b64":"X2FjbWUtY2hhbGxlbmdlLm90aGVyLmV4YW1wbGUuY29tLg==","data_b64":["dGVzdC10b2tlbg=="]}`,
				`{"line_index":8,"record_type":"CNAME","dname_b64":"X2FjbWUtY2hhbGxlbmdl","data_b64":["dGVzdC10b2tlbg=="]}`,
				`{"line_index":9,"record_type":"TXT","dname_b64":"X2FjbWUtY2hhbGxlbmdlLmV4YW1wbGUuY29t","data_b64":["dGVzdC10b2tlbg=="]}`,
				`{"line_index":10,"record_type":"TXT","dname_b64":"X2FjbWUtY2hhbGxlbmdl","data_b64":["dGVzdC10b2tlbg==","b3RoZXItdG9rZW4="]}`,
			}
			if edits.Load() == 0 {
				records = append(records,
					`{"line_index":5,"record_type":"TXT","dname_b64":"X0FDTUUtQ0hBTExFTkdFLkV4YW1wbGUuY29tLg==","data_b64":["dGVzdC10b2tlbg=="]}`,
					`{"line_index":11,"record_type":"TXT","dname_b64":"X2FjbWUtY2hhbGxlbmdl","data_b64":["dGVzdC0=","dG9rZW4="]}`,
				)
			}
			fmt.Fprintf(w, `{"status":1,"data":[%s]}`, strings.Join(records, ","))
		case "/execute/DNS/mass_edit_zone":
			edits.Add(1)
			if query.Get("serial") != "2024030401" || query.Has("add") ||
				!reflect.DeepEqual(query["remove"], []string{"5", "11"}) {
				t.Errorf("expected only matching lines 5 and 11 to be removed, got %v", query)
			}
			fmt.Fprint(w, `{"status":1}`)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewClient(Config{Endpoint: server.URL})
	if err := client.AddTXTRecord("example.com", "_acme-challenge", "test-token", 300); err != nil {
		t.Fatalf("present existing record: %v", err)
	}
	if got := edits.Load(); got != 0 {
		t.Fatalf("present made %d edits, want none", got)
	}
	for i := 0; i < 2; i++ {
		if err := client.DeleteTXTRecord("example.com", "_acme-challenge", "test-token"); err != nil {
			t.Fatalf("cleanup attempt %d: %v", i+1, err)
		}
		if got := edits.Load(); got != 1 {
			t.Fatalf("after cleanup attempt %d: got %d edits, want 1", i+1, got)
		}
	}
}

func TestDeleteTXTRecordEditError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/execute/DNS/parse_zone":
			fmt.Fprint(w, `{"status":1,"data":[{"record_type":"SOA","data_b64":["bnM=","YWRtaW4=","MjAyNDAzMDQwMQ=="]},{"line_index":0,"record_type":"TXT","dname_b64":"X2FjbWUtY2hhbGxlbmdl","data_b64":["dGVzdC10b2tlbg=="]}]}`)
		case "/execute/DNS/mass_edit_zone":
			if got := r.URL.Query().Get("remove"); got != "0" {
				t.Errorf("unexpected remove: %q", got)
			}
			fmt.Fprint(w, `{"status":0,"errors":["serial mismatch"]}`)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewClient(Config{Endpoint: server.URL})
	if err := client.DeleteTXTRecord("example.com", "_acme-challenge", "test-token"); err == nil || !strings.Contains(err.Error(), "serial mismatch") {
		t.Fatalf("expected serial mismatch error, got %v", err)
	}
}
