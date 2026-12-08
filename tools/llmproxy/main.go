// Command llmproxy 是一个极简的本地 LLM 反向代理，用于「拦截并分析」mizar 发往上游
// 网关的所有 /chat/completions 请求：记录每个请求的规模（消息条数、字符数、tools 体积、
// 估算 token、system 占比）与响应里的 usage（prompt / completion / cached tokens），
// 逐行写入 JSONL，便于量化「几千 token、缓存命中率低」的请求都是哪些来源。
//
// 用法：
//
//	go build -o llmproxy ./tools/llmproxy
//	UPSTREAM=http://172.16.10.211:3002 LISTEN=127.0.0.1:8899 ./llmproxy
//	# 然后把 mizar 的 base_url 指向 http://127.0.0.1:8899/v1 重启即可看到全部流量。
//
// 它只做透传，鉴权头/请求体原样转发，不影响功能；解析失败也照常透传。
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

var (
	upstream = envOr("UPSTREAM", "http://172.16.10.211:3002")
	listen   = envOr("LISTEN", "127.0.0.1:8899")
	logPath  = envOr("LOGFILE", "./llmproxy.jsonl")

	mu   sync.Mutex
	file *os.File
	seq  int64
)

// usage 字段可能嵌在嵌套对象里（prompt_tokens_details），用扁平字段逐个抓最后一次出现值，
// 比匹配整个 usage 对象（含平衡括号）稳妥得多。SSE 末帧或普通 JSON 都能命中。
var (
	promptRe = regexp.MustCompile(`"prompt_tokens"\s*:\s*(\d+)`)
	compRe   = regexp.MustCompile(`"completion_tokens"\s*:\s*(\d+)`)
	cachedRe = regexp.MustCompile(`"cached_tokens"\s*:\s*(\d+)`)
)

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func main() {
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		log.Fatalf("open logfile: %v", err)
	}
	file = f

	http.HandleFunc("/", handle)
	log.Printf("llmproxy: listen=%s upstream=%s log=%s", listen, upstream, logPath)
	if err := http.ListenAndServe(listen, nil); err != nil {
		log.Fatalf("serve: %v", err)
	}
}

func handle(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	n := atomic.AddInt64(&seq, 1)

	// 读请求体（LLM 请求一般几 MB 内）
	body, _ := io.ReadAll(r.Body)
	r.Body.Close()

	reqInfo := summarizeRequest(body)

	// 构造上游请求
	url := upstream + r.URL.RequestURI()
	upReq, err := http.NewRequestWithContext(r.Context(), r.Method, url, bytes.NewReader(body))
	if err != nil {
		http.Error(w, err.Error(), 502)
		return
	}
	copyHeaders(upReq.Header, r.Header)

	hc := &http.Client{Timeout: 10 * time.Minute}
	resp, err := hc.Do(upReq)
	if err != nil {
		http.Error(w, "upstream: "+err.Error(), 502)
		record(n, start, r, reqInfo, 0, respSummary{})
		return
	}
	defer resp.Body.Close()

	// 透传响应头
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)

	// 边转发边缓冲，末尾解析 usage
	var buf bytes.Buffer
	flusher, _ := w.(http.Flusher)
	bufRead(r.Context(), resp.Body, func(chunk []byte) {
		_, _ = w.Write(chunk)
		if flusher != nil {
			flusher.Flush()
		}
		buf.Write(chunk)
	})

	respInfo := parseUsage(buf.Bytes())
	record(n, start, r, reqInfo, resp.StatusCode, respInfo)
}

// bufRead 分块读源并回调，直到 EOF/错误。
func bufRead(ctx interface{ Done() <-chan struct{} }, src io.Reader, onChunk func([]byte)) {
	buf := make([]byte, 32*1024)
	for {
		nr, err := src.Read(buf)
		if nr > 0 {
			chunk := make([]byte, nr)
			copy(chunk, buf[:nr])
			onChunk(chunk)
		}
		if err != nil {
			return
		}
	}
}

func copyHeaders(dst, src http.Header) {
	for k, vs := range src {
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

// reqSummary 请求规模摘要。
type reqSummary struct {
	Model      string `json:"model,omitempty"`
	Stream     bool   `json:"stream"`
	NMessages  int    `json:"n_messages"`
	MsgChars   int    `json:"msg_chars"`
	SysChars   int    `json:"sys_chars"`
	NTools     int    `json:"n_tools"`
	ToolsChars int    `json:"tools_chars"`
	EstTokens  int    `json:"est_tokens"`
	FirstRole  string `json:"first_role,omitempty"`
	SysHead    string `json:"sys_head,omitempty"` // system 前 80 字，用于识别来源
}

func summarizeRequest(body []byte) reqSummary {
	var s reqSummary
	var raw struct {
		Model    string            `json:"model"`
		Stream   bool              `json:"stream"`
		Messages []json.RawMessage `json:"messages"`
		Tools    []json.RawMessage `json:"tools"`
	}
	if json.Unmarshal(body, &raw) != nil {
		return s
	}
	s.Model = raw.Model
	s.Stream = raw.Stream
	s.NMessages = len(raw.Messages)
	for i, m := range raw.Messages {
		var mm struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(m, &mm) != nil {
			continue
		}
		if i == 0 {
			s.FirstRole = mm.Role
		}
		cs := contentText(mm.Content)
		s.MsgChars += len(cs)
		if mm.Role == "system" {
			s.SysChars += len(cs)
			if s.SysHead == "" {
				s.SysHead = headRunes(cs, 80)
			}
		}
	}
	s.NTools = len(raw.Tools)
	tb, _ := json.Marshal(raw.Tools)
	s.ToolsChars = len(tb)
	s.EstTokens = (s.MsgChars + s.ToolsChars) / 2
	return s
}

// contentText 兼容 content 为 string 或 [{type,text}] 数组。
func contentText(c json.RawMessage) string {
	if len(c) == 0 {
		return ""
	}
	var str string
	if json.Unmarshal(c, &str) == nil {
		return str
	}
	var parts []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(c, &parts) == nil {
		var b bytes.Buffer
		for _, p := range parts {
			b.WriteString(p.Text)
		}
		return b.String()
	}
	return string(c)
}

func headRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		r = r[:n]
	}
	return string(r)
}

// respSummary 响应 usage 摘要。
type respSummary struct {
	PromptTokens     int `json:"prompt_tokens,omitempty"`
	CompletionTokens int `json:"completion_tokens,omitempty"`
	CachedTokens     int `json:"cached_tokens,omitempty"`
}

func parseUsage(b []byte) respSummary {
	var s respSummary
	s.PromptTokens = lastInt(promptRe, b)
	s.CompletionTokens = lastInt(compRe, b)
	s.CachedTokens = lastInt(cachedRe, b)
	return s
}

// lastInt 返回正则所有匹配中最后一次出现的数字（0 = 无匹配）。
func lastInt(re *regexp.Regexp, b []byte) int {
	ms := re.FindAllSubmatch(b, -1)
	if len(ms) == 0 {
		return 0
	}
	v, _ := strconv.Atoi(string(ms[len(ms)-1][1]))
	return v
}

type recordLine struct {
	Seq        int64       `json:"seq"`
	TS         string      `json:"ts"`
	Ms         int64       `json:"ms"`
	Method     string      `json:"method"`
	Path       string      `json:"path"`
	Status     int         `json:"status"`
	Req        reqSummary  `json:"req"`
	Usage      respSummary `json:"usage"`
	ClientHint string      `json:"ua,omitempty"`
}

func record(n int64, start time.Time, r *http.Request, req reqSummary, status int, resp respSummary) {
	line := recordLine{
		Seq: n, TS: start.Format(time.RFC3339), Ms: time.Since(start).Milliseconds(),
		Method: r.Method, Path: r.URL.Path, Status: status, Req: req, Usage: resp,
		ClientHint: r.Header.Get("User-Agent"),
	}
	b, _ := json.Marshal(line)
	mu.Lock()
	fmt.Fprintln(file, string(b))
	mu.Unlock()
	// 控制台也打一行精简摘要，方便实时看
	log.Printf("#%d %s %s model=%s msgs=%d chars=%d tools=%d est=%dt in=%d cached=%d out=%d %dms",
		n, r.Method, r.URL.Path, req.Model, req.NMessages, req.MsgChars, req.NTools, req.EstTokens,
		resp.PromptTokens, resp.CachedTokens, resp.CompletionTokens, time.Since(start).Milliseconds())
}

// 让 strconv 被使用（保留扩展余地）

