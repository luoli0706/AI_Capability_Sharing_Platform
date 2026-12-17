package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ascp-backend/internal/config"

	"go.uber.org/zap"
)

type mockAlertEmailService struct {
	alerts []struct {
		To      string
		Subject string
		Body    string
	}
}

func (m *mockAlertEmailService) SendPublicRegisterCode(context.Context, string, string) error {
	return nil
}
func (m *mockAlertEmailService) SendBindEmailCode(context.Context, uint64, string, string) error {
	return nil
}
func (m *mockAlertEmailService) SendResetPasswordCode(context.Context, string, string) (string, error) {
	return "", nil
}
func (m *mockAlertEmailService) SendPasswordResetNotice(context.Context, string, string) error {
	return nil
}
func (m *mockAlertEmailService) VerifyCode(string, string, string) error {
	return nil
}
func (m *mockAlertEmailService) SendSystemAlert(_ context.Context, toEmail, subject, bodyText string) error {
	m.alerts = append(m.alerts, struct {
		To      string
		Subject string
		Body    string
	}{To: toEmail, Subject: subject, Body: bodyText})
	return nil
}

func TestESAHealthMonitor_CircuitBreakerAndAlerts(t *testing.T) {
	var statusCode atomic.Int32
	statusCode.Store(http.StatusForbidden) // Healthy ESA Edge Routine rejects unauth probe with 403

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(statusCode.Load()))
	}))
	defer srv.Close()

	emailSvc := &mockAlertEmailService{}
	now := time.Date(2026, 12, 18, 2, 0, 0, 0, time.UTC)

	mon := NewESAHealthMonitor(config.ESAMediaConfig{
		BaseURL:        srv.URL,
		AuthPrivateKey: "secret-key",
		ObjectPrefix:   "media-obf",
		AlertEmail:     "luoli6710@gmail.com",
	}, emailSvc, zap.NewNop())
	mon.nowFunc = func() time.Time { return now }

	// 1. Healthy probe -> remains available, 0 alerts
	if !mon.ProbeOnce(context.Background()) {
		t.Fatalf("expected healthy 403 probe to succeed")
	}
	if !mon.IsAvailable() || len(emailSvc.alerts) != 0 {
		t.Fatalf("expected available=true and 0 alerts, got available=%v alerts=%d", mon.IsAvailable(), len(emailSvc.alerts))
	}

	// 2. Simulate ESA outage (502 Bad Gateway)
	statusCode.Store(http.StatusBadGateway)
	for i := 0; i < 2; i++ {
		if mon.ProbeOnce(context.Background()) {
			t.Fatalf("expected probe %d to fail on 502", i+1)
		}
		if !mon.IsAvailable() {
			t.Fatalf("should not trip before 3rd consecutive failure")
		}
	}
	// 3rd failure trips circuit and sends 1 alert
	if mon.ProbeOnce(context.Background()) {
		t.Fatalf("expected 3rd probe to fail")
	}
	if mon.IsAvailable() {
		t.Fatalf("expected circuit breaker to trip after 3 failures")
	}
	if len(emailSvc.alerts) != 1 {
		t.Fatalf("expected 1 alert email, got %d", len(emailSvc.alerts))
	}
	if emailSvc.alerts[0].To != "luoli6710@gmail.com" || !strings.Contains(emailSvc.alerts[0].Subject, "告警") {
		t.Fatalf("unexpected alert email: %+v", emailSvc.alerts[0])
	}

	// 3. Further failures within cooldown do NOT spam emails
	now = now.Add(30 * time.Minute)
	mon.ProbeOnce(context.Background())
	if len(emailSvc.alerts) != 1 {
		t.Fatalf("expected cooldown to suppress duplicate alert, got %d", len(emailSvc.alerts))
	}

	// 4. Recovery after 2 consecutive 403 probes sends recovery email
	statusCode.Store(http.StatusForbidden)
	if !mon.ProbeOnce(context.Background()) {
		t.Fatalf("expected 1st recovery probe to pass")
	}
	if mon.IsAvailable() {
		t.Fatalf("should require 2 consecutive successes to recover")
	}
	if !mon.ProbeOnce(context.Background()) {
		t.Fatalf("expected 2nd recovery probe to pass")
	}
	if !mon.IsAvailable() {
		t.Fatalf("expected circuit to recover after 2 successes")
	}
	if len(emailSvc.alerts) != 2 || !strings.Contains(emailSvc.alerts[1].Subject, "恢复") {
		t.Fatalf("expected recovery email, got %+v", emailSvc.alerts)
	}
}
