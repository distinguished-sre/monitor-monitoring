package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeNotifier struct {
	mu       sync.Mutex
	messages []string
	ctxErrs  []error
}

func (f *fakeNotifier) Send(ctx context.Context, message string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.messages = append(f.messages, message)
	f.ctxErrs = append(f.ctxErrs, ctx.Err())
	return nil
}

func (f *fakeNotifier) Name() string { return "fake" }

func newTestMonitor() *Monitor {
	return &Monitor{
		config: Config{
			Hostname:            "test",
			FailureThreshold:    2,
			NotifyBatchWindow:   time.Hour,
			MaxBatchSize:        50,
			MaxResponseBodySize: 1024,
			RequestTimeout:      time.Second,
			DNSTimeout:          time.Second,
			TCPTimeout:          time.Second,
		},
		httpClient:  &http.Client{Timeout: time.Second},
		notifyQueue: make(chan *NotifyEvent, 10),
		shutdown:    make(chan struct{}),
	}
}

func TestValidateEndpoint(t *testing.T) {
	tests := []struct {
		name    string
		ep      Endpoint
		wantErr bool
		address string
	}{
		{"http default", Endpoint{URL: "https://example.com"}, false, ""},
		{"http no url", Endpoint{Type: "http"}, true, ""},
		{"http bad scheme", Endpoint{URL: "ftp://example.com"}, true, ""},
		{"http bad status", Endpoint{URL: "https://example.com", ExpectedStatus: 99}, true, ""},
		{"dns ok", Endpoint{Type: "DNS", Host: "example.com", RecordType: "a"}, false, ""},
		{"dns unsupported", Endpoint{Type: "dns", Host: "example.com", RecordType: "MX"}, true, ""},
		{"tcp host port", Endpoint{Type: "tcp", Host: "example.com", Port: 80}, false, "example.com:80"},
		{"tcp ipv6", Endpoint{Type: "tcp", Host: "::1", Port: 80}, false, "[::1]:80"},
		{"tcp address", Endpoint{Type: "tcp", Address: "example.com:6379"}, false, "example.com:6379"},
		{"tcp bad address", Endpoint{Type: "tcp", Address: "example.com"}, true, ""},
		{"tcp bad port", Endpoint{Type: "tcp", Host: "example.com", Port: 70000}, true, ""},
		{"unknown type", Endpoint{Type: "icmp"}, true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateEndpoint(&tt.ep)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.address != "" && tt.ep.Address != tt.address {
				t.Fatalf("address = %q, want %q", tt.ep.Address, tt.address)
			}
		})
	}
}

func TestLoadConfig(t *testing.T) {
	write := func(t *testing.T, content string) string {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	valid := "endpoints:\n  - url: https://example.com\n"

	t.Run("defaults", func(t *testing.T) {
		t.Setenv("CONFIG_PATH", write(t, valid))
		cfg, err := loadConfig()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.CheckInterval != time.Minute || cfg.FailureThreshold != 2 || len(cfg.Endpoints) != 1 {
			t.Fatalf("unexpected config: %+v", cfg)
		}
	})

	tests := []struct {
		name, key, value, yaml string
	}{
		{"bad duration", "CHECK_INTERVAL", "soon", valid},
		{"zero interval", "CHECK_INTERVAL", "0s", valid},
		{"negative timeout", "REQUEST_TIMEOUT", "-1s", valid},
		{"bad int", "FAILURE_THRESHOLD", "2x", valid},
		{"zero threshold", "FAILURE_THRESHOLD", "0", valid},
		{"unknown yaml field", "", "", "endpoints:\n  - url: https://example.com\n    expectedstatus: 200\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("CONFIG_PATH", write(t, tt.yaml))
			if tt.key != "" {
				t.Setenv(tt.key, tt.value)
			}
			if _, err := loadConfig(); err == nil {
				t.Fatal("expected error")
			}
		})
	}

	t.Run("empty file", func(t *testing.T) {
		t.Setenv("CONFIG_PATH", write(t, ""))
		cfg, err := loadConfig()
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg.Endpoints) != 0 {
			t.Fatalf("endpoints = %d", len(cfg.Endpoints))
		}
	})
}

func TestCheckHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/host":
			if r.Host != "example.test" {
				w.WriteHeader(http.StatusBadRequest)
			}
		case r.URL.Path == "/teapot":
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	defer srv.Close()

	m := newTestMonitor()
	tests := []struct {
		name string
		ep   Endpoint
		want bool
	}{
		{"ok", Endpoint{URL: srv.URL + "/"}, true},
		{"unexpected status", Endpoint{URL: srv.URL + "/teapot"}, false},
		{"expected non-200", Endpoint{URL: srv.URL + "/teapot", ExpectedStatus: 418}, true},
		{"host header", Endpoint{URL: srv.URL + "/host", Headers: map[string]string{"host": "example.test"}}, true},
		{"unreachable", Endpoint{URL: "http://127.0.0.1:1/"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := m.checkHTTP(context.Background(), tt.ep); got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCheckTCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()

	m := newTestMonitor()
	if !m.checkTCP(context.Background(), Endpoint{Address: addr}) {
		t.Fatal("open port reported down")
	}
	_ = ln.Close()
	if m.checkTCP(context.Background(), Endpoint{Address: addr}) {
		t.Fatal("closed port reported up")
	}
}

func TestDNSRecordMatches(t *testing.T) {
	tests := []struct {
		name     string
		records  []string
		expected string
		want     bool
	}{
		{"ipv4", []string{"1.1.1.1", "1.0.0.1"}, "1.0.0.1", true},
		{"ipv4 miss", []string{"1.1.1.1"}, "192.0.2.1", false},
		{"ipv6 canonical", []string{"2001:db8::1"}, "2001:DB8:0:0:0:0:0:1", true},
		{"cname case", []string{"Target.Example.com"}, "target.example.com", true},
		{"empty", nil, "1.1.1.1", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := dnsRecordMatches(tt.records, tt.expected); got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestUpdateState(t *testing.T) {
	m := newTestMonitor()
	m.states.Store("svc", &ServiceState{})

	recv := func() *NotifyEvent {
		select {
		case e := <-m.notifyQueue:
			return e
		default:
			return nil
		}
	}

	m.updateState("svc", false)
	if recv() != nil {
		t.Fatal("alert before threshold")
	}
	m.updateState("svc", false)
	if e := recv(); e == nil || !e.isDown {
		t.Fatalf("expected down event, got %+v", e)
	}
	m.updateState("svc", false)
	if recv() != nil {
		t.Fatal("duplicate down event")
	}
	m.updateState("svc", true)
	if e := recv(); e == nil || e.isDown {
		t.Fatalf("expected recovery event, got %+v", e)
	}
	m.updateState("svc", true)
	if recv() != nil {
		t.Fatal("recovery event without outage")
	}
}

func TestUpdateStateSingleFailureResets(t *testing.T) {
	m := newTestMonitor()
	m.states.Store("svc", &ServiceState{})
	m.updateState("svc", false)
	m.updateState("svc", true)
	m.updateState("svc", false)
	if len(m.notifyQueue) != 0 {
		t.Fatal("non-consecutive failures must not alert")
	}
}

func TestNotificationWorkerFlushesOnShutdown(t *testing.T) {
	m := newTestMonitor()
	n := &fakeNotifier{}

	m.wg.Add(1)
	go m.notificationWorker(context.Background(), []Notifier{n})

	now := time.Now()
	m.notifyQueue <- &NotifyEvent{endpoint: "https://a.example", isDown: true, timestamp: now, failTime: now}
	m.notifyQueue <- &NotifyEvent{endpoint: "tcp://b:1", timestamp: now.Add(90 * time.Second), failTime: now}
	close(m.notifyQueue)
	m.wg.Wait()

	if len(n.messages) != 1 {
		t.Fatalf("messages = %d, want 1", len(n.messages))
	}
	msg := n.messages[0]
	for _, want := range []string{"Services DOWN", "`https://a.example`", "Services RECOVERED", "Downtime: 1m30s"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message missing %q:\n%s", want, msg)
		}
	}
}

func TestWebhookNotifierRedactsURL(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL + "/secret-token"
	srv.Close()

	n := &WebhookNotifier{
		name:       "test",
		url:        url,
		httpClient: &http.Client{Timeout: time.Second},
		formatFunc: func(msg string) map[string]any { return map[string]any{"text": msg} },
	}
	err := n.Send(context.Background(), "hi")
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("error leaks URL: %v", err)
	}
}

func TestWebhookNotifierStatus(t *testing.T) {
	var status = http.StatusNoContent
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
	}))
	defer srv.Close()

	n := &WebhookNotifier{
		name:       "test",
		url:        srv.URL,
		httpClient: srv.Client(),
		formatFunc: func(msg string) map[string]any { return map[string]any{"text": msg} },
	}
	if err := n.Send(context.Background(), "hi"); err != nil {
		t.Fatalf("204 should succeed: %v", err)
	}
	status = http.StatusInternalServerError
	if err := n.Send(context.Background(), "hi"); err == nil {
		t.Fatal("500 should fail")
	}
}

func TestCheckServiceRetryStopsOnCancel(t *testing.T) {
	m := newTestMonitor()
	m.config.RetryDelay = time.Hour
	m.states.Store("tcp://127.0.0.1:1", &ServiceState{})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		m.checkService(ctx, Endpoint{Type: "tcp", Address: "127.0.0.1:1"})
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("checkService did not return after cancel")
	}
}
