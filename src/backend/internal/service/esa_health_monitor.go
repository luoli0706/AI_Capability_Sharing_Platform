package service

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"ascp-backend/internal/config"

	"go.uber.org/zap"
)

const (
	defaultESAProbeInterval      = 60 * time.Second
	defaultESAStartupProbeDelay  = 15 * time.Second
	defaultESAFailureThreshold   = 3
	defaultESARecoveryThreshold  = 2
	defaultESAAlertCooldown      = 6 * time.Hour
	defaultESAProbeTimeout       = 5 * time.Second
)

// ESAHealthMonitor periodically probes the ESA media endpoint and trips an
// automatic fallback circuit breaker + DirectMail alert when ESA becomes unavailable.
type ESAHealthMonitor struct {
	cfg               config.ESAMediaConfig
	emailSvc          EmailService
	logger            *zap.Logger
	httpClient        *http.Client
	probeInterval     time.Duration
	startupDelay      time.Duration
	failureThreshold  int
	recoveryThreshold int
	alertCooldown     time.Duration
	nowFunc           func() time.Time

	mu                   sync.RWMutex
	degraded             bool
	consecutiveFailures  int
	consecutiveSuccesses int
	lastAlertAt          time.Time
	lastErr              string
}

// NewESAHealthMonitor creates an ESAHealthMonitor with safe production defaults.
func NewESAHealthMonitor(cfg config.ESAMediaConfig, emailSvc EmailService, logger *zap.Logger) *ESAHealthMonitor {
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	cfg.ObjectPrefix = strings.Trim(strings.TrimSpace(cfg.ObjectPrefix), "/")
	if cfg.ObjectPrefix == "" {
		cfg.ObjectPrefix = "media-obf"
	}
	cfg.AlertEmail = strings.TrimSpace(cfg.AlertEmail)
	if logger == nil {
		logger = zap.NewNop()
	}
	return &ESAHealthMonitor{
		cfg:      cfg,
		emailSvc: emailSvc,
		logger:   logger,
		httpClient: &http.Client{
			Timeout: defaultESAProbeTimeout,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		probeInterval:     defaultESAProbeInterval,
		startupDelay:      defaultESAStartupProbeDelay,
		failureThreshold:  defaultESAFailureThreshold,
		recoveryThreshold: defaultESARecoveryThreshold,
		alertCooldown:     defaultESAAlertCooldown,
		nowFunc:           time.Now,
	}
}

// IsAvailable reports whether ESA acceleration should currently be used.
func (m *ESAHealthMonitor) IsAvailable() bool {
	if m == nil {
		return true
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return !m.degraded
}

func (m *ESAHealthMonitor) probeURL() string {
	return fmt.Sprintf("%s/%s/__ascp_health_probe__.bin", m.cfg.BaseURL, m.cfg.ObjectPrefix)
}

// ProbeOnce performs a single lightweight HEAD check against the ESA Edge Routine
// (without auth_key, so it never triggers an OSS origin pull).
func (m *ESAHealthMonitor) ProbeOnce(ctx context.Context) bool {
	if m == nil || m.cfg.BaseURL == "" {
		return true
	}

	probeTarget := m.probeURL()
	reqCtx, cancel := context.WithTimeout(ctx, defaultESAProbeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodHead, probeTarget, nil)
	if err != nil {
		m.recordFailure(ctx, fmt.Sprintf("build probe request: %v", err))
		return false
	}

	resp, err := m.httpClient.Do(req)
	if err != nil {
		m.recordFailure(ctx, fmt.Sprintf("request error: %v", err))
		return false
	}
	_ = resp.Body.Close()

	if m.isHealthyStatus(resp.StatusCode) {
		m.recordSuccess(ctx)
		return true
	}

	m.recordFailure(ctx, fmt.Sprintf("unexpected HTTP status %d from %s", resp.StatusCode, probeTarget))
	return false
}

func (m *ESAHealthMonitor) isHealthyStatus(statusCode int) bool {
	if strings.TrimSpace(m.cfg.AuthPrivateKey) != "" {
		// Unauthenticated probe must be rejected by ESA Edge Routine (403/401).
		return statusCode == http.StatusForbidden || statusCode == http.StatusUnauthorized
	}
	return statusCode >= 200 && statusCode < 500
}

func (m *ESAHealthMonitor) recordFailure(ctx context.Context, reason string) {
	now := m.nowFunc()
	var shouldAlert bool
	var failures int

	m.mu.Lock()
	m.consecutiveFailures++
	m.consecutiveSuccesses = 0
	m.lastErr = reason
	failures = m.consecutiveFailures
	if m.consecutiveFailures >= m.failureThreshold {
		if !m.degraded {
			m.degraded = true
			m.logger.Warn("ESA health check tripped circuit breaker; falling back to ECS /raw",
				zap.Int("consecutive_failures", m.consecutiveFailures),
				zap.String("reason", reason),
			)
		}
		if m.lastAlertAt.IsZero() || now.Sub(m.lastAlertAt) >= m.alertCooldown {
			m.lastAlertAt = now
			shouldAlert = true
		}
	}
	m.mu.Unlock()

	if shouldAlert {
		m.sendAlertEmail(
			ctx,
			"【ASCP告警】ESA 图片加速服务不可用，已自动回退至 ECS",
			fmt.Sprintf(
				"告警时间：%s\n探测地址：%s\n连续失败次数：%d 次\n失败原因：%s\n\n"+
					"系统已自动将图片加速链路熔断并回退至 ECS 原接口（/api/v1/kb/:id/documents/:docId/raw），"+
					"用户访问不受影响；待 ESA 连续探测恢复后将自动切回并发送恢复通知。",
				formatShanghaiTime(now), m.probeURL(), failures, reason,
			),
		)
	}
}

func (m *ESAHealthMonitor) recordSuccess(ctx context.Context) {
	now := m.nowFunc()
	var shouldRecover bool
	var prevErr string

	m.mu.Lock()
	m.consecutiveFailures = 0
	m.consecutiveSuccesses++
	if m.degraded && m.consecutiveSuccesses >= m.recoveryThreshold {
		m.degraded = false
		m.lastAlertAt = time.Time{}
		prevErr = m.lastErr
		m.lastErr = ""
		shouldRecover = true
		m.logger.Info("ESA health check recovered; resuming ESA media acceleration",
			zap.Int("consecutive_successes", m.consecutiveSuccesses),
		)
	}
	m.mu.Unlock()

	if shouldRecover {
		m.sendAlertEmail(
			ctx,
			"【ASCP恢复】ESA 图片加速服务已恢复正常",
			fmt.Sprintf(
				"恢复时间：%s\n探测地址：%s\n此前异常原因：%s\n\n"+
					"ESA 边缘节点已连续通过健康检查，系统已自动恢复 ESA + OSS 图片加速。",
				formatShanghaiTime(now), m.probeURL(), prevErr,
			),
		)
	}
}

func (m *ESAHealthMonitor) sendAlertEmail(ctx context.Context, subject, bodyText string) {
	if m.emailSvc == nil || m.cfg.AlertEmail == "" {
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := m.emailSvc.SendSystemAlert(sendCtx, m.cfg.AlertEmail, subject, bodyText); err != nil {
		m.logger.Warn("failed to send ESA alert email",
			zap.String("to", m.cfg.AlertEmail),
			zap.String("subject", subject),
			zap.Error(err),
		)
	}
}

// Start runs the periodic ESA health probe loop until ctx is canceled.
func (m *ESAHealthMonitor) Start(ctx context.Context) {
	if m == nil || m.cfg.BaseURL == "" {
		return
	}
	go func() {
		delayTimer := time.NewTimer(m.startupDelay)
		select {
		case <-ctx.Done():
			delayTimer.Stop()
			return
		case <-delayTimer.C:
			m.ProbeOnce(ctx)
		}

		ticker := time.NewTicker(m.probeInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				m.ProbeOnce(ctx)
			}
		}
	}()
}

func formatShanghaiTime(t time.Time) string {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = time.FixedZone("CST", 8*3600)
	}
	return t.In(loc).Format("2006-01-02 15:04:05 MST")
}
