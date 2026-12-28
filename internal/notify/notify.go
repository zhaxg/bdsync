// Package notify -- 后台服务的告警通知（Windows 弹窗 + Webhook 推送）。
//
// 场景：daemon 无人值守运行，登录过期/阻塞/持续失败等问题如果只写日志，
// 用户可能几天后才发现。通知把关键事件推到微信/手机通知栏。
//
// 去重：同类告警在 cooldown 窗口内只发一次，避免网络抖动时刷屏。
package notify

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Notifier -- 告警通知器。
type Notifier struct {
	Toast    bool          // Windows 桌面弹窗（非 Windows 自动跳过）
	Webhook  string        // Server酱 / Bark / 企业微信 等 URL
	Cooldown time.Duration // 同 key 去重窗口（0 = 30 分钟）

	mu       sync.Mutex
	lastSent map[string]time.Time
}

const defaultCooldown = 30 * time.Minute

// logf -- 日志回调（复用 daemon 的 logf，通知内容也留痕）。
var logf func(string, ...any)

// SetLogger -- 设置日志回调（daemon 启动时调一次）。
func SetLogger(f func(string, ...any)) { logf = f }

// Send -- 发送告警。key 用于去重（同一 key 在 cooldown 内只发一次）。
func (n *Notifier) Send(key, title, message string) {
	if n == nil {
		return
	}
	cd := n.Cooldown
	if cd <= 0 {
		cd = defaultCooldown
	}
	n.mu.Lock()
	if n.lastSent == nil {
		n.lastSent = make(map[string]time.Time)
	}
	if t, ok := n.lastSent[key]; ok && time.Since(t) < cd {
		n.mu.Unlock()
		return
	}
	n.lastSent[key] = time.Now()
	n.mu.Unlock()
	n.dispatch(title, message)
}

// SendCritical -- 关键告警（登录过期等），绕过去重（修好前只发一次，由调用方控制）。
func (n *Notifier) SendCritical(key, title, message string) {
	if n == nil {
		return
	}
	n.mu.Lock()
	if n.lastSent == nil {
		n.lastSent = make(map[string]time.Time)
	}
	n.lastSent[key] = time.Now()
	n.mu.Unlock()
	n.dispatch(title, message)
}

// dispatch -- 实际发送（弹窗 + webhook）。
func (n *Notifier) dispatch(title, message string) {
	if n.Toast && runtime.GOOS == "windows" {
		go n.sendToast(title, message)
	}
	if n.Webhook != "" {
		go n.sendWebhook(title, message)
	}
}

// sendToast -- Windows 通知中心弹窗（系统自带 PowerShell，无需装模块）。
func (n *Notifier) sendToast(title, message string) {
	ps := fmt.Sprintf(`
[Windows.UI.Notifications.ToastNotificationManager, Windows.UI.Notifications, ContentType = WindowsRuntime] | Out-Null
[Windows.Data.Xml.Dom.XmlDocument, Windows.Data.Xml.Dom.XmlDocument, ContentType = WindowsRuntime] | Out-Null
$xml = [Windows.UI.Notifications.ToastNotificationManager]::GetTemplateContent([Windows.UI.Notifications.ToastTemplateType]::ToastText02)
$textNodes = $xml.GetElementsByTagName('text')
$textNodes.Item(0).AppendChild($xml.CreateTextNode(%q)) | Out-Null
$textNodes.Item(1).AppendChild($xml.CreateTextNode(%q)) | Out-Null
$toast = [Windows.UI.Notifications.ToastNotification]::new($xml)
[Windows.UI.Notifications.ToastNotificationManager]::CreateToastNotifier('bdsync').Show($toast)
`, title, message)

	cmd := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", ps)
	if err := cmd.Run(); err != nil && logf != nil {
		logf("[通知] 弹窗失败: %v", err)
	}
}

// sendWebhook -- POST JSON 到 webhook URL。
//
// Server酱 实测必须用 JSON（form 表单会报 30001 database error）。
// payload 按服务类型自动适配字段名。
func (n *Notifier) sendWebhook(title, message string) {
	payload := buildPayload(n.Webhook, title, message)
	body, err := json.Marshal(payload)
	if err != nil {
		if logf != nil {
			logf("[通知] payload 构建失败: %v", err)
		}
		return
	}

	req, err := http.NewRequest("POST", n.Webhook, bytes.NewReader(body))
	if err != nil {
		if logf != nil {
			logf("[通知] 请求构建失败: %v", err)
		}
		return
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		if logf != nil {
			logf("[通知] 发送失败: %v", err)
		}
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 && logf != nil {
		logf("[通知] HTTP %d", resp.StatusCode)
	}
}

// buildPayload -- 根据 webhook URL 特征选择字段名。
func buildPayload(webhookURL, title, message string) map[string]any {
	switch {
	case strings.Contains(webhookURL, "sctapi.ftqq.com"):
		// Server酱：title + despn（JSON 格式）
		return map[string]any{"title": title, "despn": message}
	case strings.Contains(webhookURL, "api.day.app"):
		// Bark：title + body
		return map[string]any{"title": title, "body": message}
	case strings.Contains(webhookURL, "qyapi.weixin.qq.com"):
		// 企业微信机器人
		return map[string]any{
			"msgtype": "text",
			"text":    map[string]string{"content": title + "\n" + message},
		}
	case strings.Contains(webhookURL, "oapi.dingtalk.com"):
		// 钉钉机器人
		return map[string]any{
			"msgtype": "text",
			"text":    map[string]string{"content": title + "\n" + message},
		}
	default:
		// 通用：尽量兼容
		return map[string]any{"title": title, "message": message, "body": message, "despn": message}
	}
}
