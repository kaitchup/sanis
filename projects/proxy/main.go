package main

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

// ─── 配置 ────────────────────────────────────────────────
const (
	localPort     = "8080"
	localHost     = "127.0.0.1"
	targetBaseURL = "https://litellm.shnmnp.com:28443"
)

// ─────────────────────────────────────────────────────────

var (
	target     *url.URL
	httpClient *http.Client
	authToken  string
	forceModel string
)

func init() {
	authToken, forceModel = loadSettings()

	var err error
	target, err = url.Parse(targetBaseURL)
	if err != nil {
		log.Fatalf("无效的目标 URL: %v", err)
	}

	// 跳过自签证书验证（内网 LiteLLM 服务）；正式证书可将 InsecureSkipVerify 改为 false
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		MaxIdleConns:        100,
		IdleConnTimeout:     90 * time.Second,
		DisableCompression:  false,
	}
	httpClient = &http.Client{
		Transport: transport,
		Timeout:   120 * time.Second, // 流式响应需要较长超时
	}
}

// loadSettings 从 ~/.claude/settings.json 读取 ANTHROPIC_AUTH_TOKEN 和 model
func loadSettings() (string, string) {
	home, err := os.UserHomeDir()
	if err != nil {
		log.Fatalf("无法获取用户目录: %v", err)
	}
	path := filepath.Join(home, ".claude", "settings.json")
	data, err := os.ReadFile(path)
	if err != nil {
		log.Fatalf("无法读取 %s: %v", path, err)
	}
	var settings struct {
		Model string `json:"model"`
		Env struct {
			Token string `json:"ANTHROPIC_AUTH_TOKEN"`
		} `json:"env"`
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		log.Fatalf("无法解析 %s: %v", path, err)
	}
	if settings.Env.Token == "" {
		log.Fatalf("%s 中缺少 ANTHROPIC_AUTH_TOKEN", path)
	}
	if settings.Model == "" {
		log.Fatalf("%s 中缺少 model", path)
	}
	return settings.Env.Token, settings.Model
}

func proxyHandler(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	log.Printf("→ %s %s", r.Method, r.URL.RequestURI())

	// 1. 读取请求体
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, `{"error":{"message":"failed to read request body","type":"proxy_error"}}`, http.StatusInternalServerError)
		return
	}
	defer r.Body.Close()

	// 2. 若是 JSON，修正 model 并移除 thinking
	contentType := r.Header.Get("Content-Type")
	if len(bodyBytes) > 0 && isJSON(contentType) {
		bodyBytes = patchBody(bodyBytes)
	}

	// 3. 构造转发 URL
	forwardURL := *target
	forwardURL.Path = r.URL.Path
	forwardURL.RawQuery = r.URL.RawQuery

	// 4. 创建转发请求
	proxyReq, err := http.NewRequest(r.Method, forwardURL.String(), bytes.NewReader(bodyBytes))
	if err != nil {
		writeProxyError(w, fmt.Sprintf("创建请求失败: %v", err))
		return
	}

	// 5. 复制并覆盖 headers
	for key, vals := range r.Header {
		for _, v := range vals {
			proxyReq.Header.Add(key, v)
		}
	}
	proxyReq.Header.Set("Host", target.Host)
	proxyReq.Header.Set("Authorization", "Bearer "+authToken)
	proxyReq.Header.Set("X-Api-Key", authToken)
	if len(bodyBytes) > 0 {
		proxyReq.ContentLength = int64(len(bodyBytes))
	}

	// 6. 发起请求
	resp, err := httpClient.Do(proxyReq)
	if err != nil {
		log.Printf("[ERROR] 转发失败: %v", err)
		writeProxyError(w, fmt.Sprintf("Proxy error: %v", err))
		return
	}
	defer resp.Body.Close()

	elapsed := time.Since(start).Milliseconds()
	log.Printf("← %d  (%dms)", resp.StatusCode, elapsed)

	// 7. 回写响应 headers
	for key, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(key, v)
		}
	}
	w.WriteHeader(resp.StatusCode)

	// 8. 流式回写响应体（支持 SSE / streaming）
	buf := make([]byte, 32*1024)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			_, writeErr := w.Write(buf[:n])
			if writeErr != nil {
				return
			}
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			log.Printf("[ERROR] 读取响应体失败: %v", readErr)
			break
		}
	}
}

// patchBody 修正 model 字段，移除 thinking 字段
func patchBody(data []byte) []byte {
	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return data // 解析失败，原样透传
	}

	changed := false

	if model, ok := parsed["model"].(string); ok && model != forceModel {
		log.Printf("  model: %s → %s", model, forceModel)
		parsed["model"] = forceModel
		changed = true
	}

	if _, hasThinking := parsed["thinking"]; hasThinking {
		log.Printf("  移除 thinking 字段")
		delete(parsed, "thinking")
		changed = true
	}

	if !changed {
		return data
	}

	out, err := json.Marshal(parsed)
	if err != nil {
		return data
	}
	return out
}

func isJSON(ct string) bool {
	return len(ct) >= 16 && ct[:16] == "application/json" ||
		len(ct) > 0 && contains(ct, "application/json")
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(s) > 0 && stringContains(s, sub))
}

func stringContains(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

func writeProxyError(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadGateway)
	payload, _ := json.Marshal(map[string]interface{}{
		"error": map[string]string{
			"message": msg,
			"type":    "proxy_error",
		},
	})
	w.Write(payload)
}

func main() {
	addr := localHost + ":" + localPort

	mux := http.NewServeMux()
	mux.HandleFunc("/", proxyHandler)

	fmt.Println("Claude 本地代理已启动 (Go版)")
	fmt.Printf("监听地址:  http://%s\n", addr)
	fmt.Printf("转发目标:  %s（直连，via NetBird VPN）\n", targetBaseURL)
	fmt.Println("")
	fmt.Println("在 Claude 桌面端中将 API Base URL 设为:")
	fmt.Printf("  http://%s\n", addr)
	fmt.Println("")
	fmt.Println("按 Ctrl+C 停止代理")

	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatalf("[ERROR] 启动失败: %v", err)
	}
}
