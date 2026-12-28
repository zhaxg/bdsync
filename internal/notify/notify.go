// Package notify -- 后台服务的告警通知（Windows 弹窗 + 微信推送）。
//
// 场景：daemon 无人值守运行，登录过期/阻塞/持续失败等问题如果只写日志，
// 用户可能几天后才发现。通知把关键事件推到微信/手机通知栏。
//
// 支持的推送渠道（webhook 字段自动识别）：
//   - PushPlus:   填 token（如 "abc123..."）
//   - Server酱:   填 URL（https://sctapi.ftqq.com/<KEY>.send）
//   - Bark:       填 URL（https://api.day.app/<KEY>）
//   - 企业微信:   填 URL（https://qyapi.weixin.qq.com/...）
//   - 钉钉:       填 URL（https://oapi.dingtalk.com/...）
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
	Webhook  string        // PushPlus token 或 webhook URL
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

// dispatch -- 实际发送（弹窗 + 微信推送）。
func (n *Notifier) dispatch(title, message string) {
	if n.Toast && runtime.GOOS == "windows" {
		go n.sendToast(title, message)
	}
	if n.Webhook != "" {
		go n.sendPush(title, message)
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

// pushPlusURL -- PushPlus 固定接口地址。
const pushPlusURL = "http://www.pushplus.plus/send"

// sendPush -- 发送到配置的推送渠道。
func (n *Notifier) sendPush(title, message string) {
	url, payload := buildRequest(n.Webhook, title, message)
	body, err := json.Marshal(payload)
	if err != nil {
		if logf != nil {
			logf("[通知] payload 构建失败: %v", err)
		}
		return
	}

	req, err := http.NewRequest("POST", url, bytes.NewReader(body))
	if err != nil {
		if logf != nil {
			logf("[通知] 请求构建失败: %v", err)
		}
		return
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")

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

// buildRequest -- 根据 webhook 配置返回 (URL, payload)。
//
// 简单规则：不含 "://" 的值视为 PushPlus token，走固定接口；
// 否则按 URL 特征识别服务类型，适配各自字段名。
func buildRequest(webhook, title, message string) (string, map[string]any) {
	// PushPlus：纯 token（无 URL）
	if !strings.Contains(webhook, "://") {
		return pushPlusURL, map[string]any{
			"token":   webhook,
			"title":   title,
			"content": message,
		}
	}

	switch {
	case strings.Contains(webhook, "sctapi.ftqq.com"):
		// Server酱：title + despn（必须 JSON，form 会报 30001）
		return webhook, map[string]any{"title": title, "despn": message}
	case strings.Contains(webhook, "api.day.app"):
		// Bark：title + body
		return webhook, map[string]any{"title": title, "body": message}
	case strings.Contains(webhook, "qyapi.weixin.qq.com"):
		// 企业微信机器人
		return webhook, map[string]any{
			"msgtype": "text",
			"text":    map[string]string{"content": title + "\n" + message},
		}
	case strings.Contains(webhook, "oapi.dingtalk.com"):
		// 钉钉机器人
		return webhook, map[string]any{
			"msgtype": "text",
			"text":    map[string]string{"content": title + "\n" + message},
		}
	default:
		// 通用 webhook
		return webhook, map[string]any{"title": title, "message": message}
	}
}
