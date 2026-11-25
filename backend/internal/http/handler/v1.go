// Package handler — /v1/* 消费者 HTTP 接口（vivid 协议同款）。
// 这套接口同时是渠道上游契约：同构实例经相同的四个端点互相对接。
//
//	POST /v1/generate   创建生成任务（NDJSON 流：首帧 jobId → 终态帧；断流携 jobId 重发续等）
//	POST /v1/uploads    参考素材预签名直传（返回 key 随 generate 的 refs 提交）
//	GET  /v1/models     可售模型裸数组（启用 + 有渠道绑定 + 全部档位已配价）
//	GET  /v1/balance    {balance}：余额积分
//
// 鉴权：Authorization: Bearer vk_...（用户 API Key，哈希落库）。
package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"backend/internal/model"
	"backend/internal/service"
	"github.com/gin-gonic/gin"
)

// v1MaxWait 同步等待终态的上限。视频单渠道预算 30 分钟、最多换几个渠道，
// 留足余量取 2 小时（与 vivid 一致）。
const v1MaxWait = 2 * time.Hour

const v1PollInterval = time.Second

type V1Handler struct {
	v1 *service.V1Service
}

func NewV1Handler(v1 *service.V1Service) *V1Handler {
	return &V1Handler{v1: v1}
}

func (h *V1Handler) auth(c *gin.Context) (*service.APIPrincipal, bool) {
	principal, err := h.v1.Authenticate(c.Request.Context(), c.GetHeader("Authorization"))
	if err != nil {
		switch {
		case errors.Is(err, service.ErrMissingAPIKey), errors.Is(err, service.ErrInvalidAPIKey):
			v1Err(c, http.StatusUnauthorized, "4011", "Invalid API key")
		case errors.Is(err, service.ErrInactiveAPIKey):
			v1Err(c, http.StatusForbidden, "4011", "Invalid API key")
		default:
			v1Err(c, http.StatusInternalServerError, "5001", "API key validation service unavailable")
		}
		return nil, false
	}
	return principal, true
}

// v1Err writes the {"error":{"code","message"}} envelope — the wire shape every
// vivid-protocol caller parses. /v1 is a machine-facing API: messages are
// always English regardless of the caller's locale (vivid parity).
func v1Err(c *gin.Context, httpStatus int, code, msg string) {
	c.JSON(httpStatus, gin.H{
		"error": gin.H{"code": code, "message": msg},
	})
}

// v1ErrorFragments rewrites known local Chinese details inside an otherwise
// English error chain. Unknown Chinese still falls back to generic English.
var v1ErrorFragments = [][2]string{
	{"参考素材已过期或不存在", "Reference asset expired or not found"},
	{"参考素材类型或格式不支持", "Unsupported reference type or format"},
	{"参考素材格式不支持", "Unsupported reference format"},
	{"参考素材超过大小上限", "Reference asset exceeds the size limit"},
	{"参考素材无效", "Invalid reference asset"},
	{"对象存储不可用", "Object storage unavailable"},
	{"预签名签发失败", "Failed to create upload URL"},
	{"无法解密上游密钥", "Failed to decrypt upstream API key"},
}

var v1ErrorPatterns = []struct {
	re   *regexp.Regexp
	repl string
}{
	{regexp.MustCompile(`参考图最多 (\d+) 个`), "At most ${1} reference images"},
	{regexp.MustCompile(`参考视频最多 (\d+) 个`), "At most ${1} reference videos"},
	{regexp.MustCompile(`参考音频最多 (\d+) 个`), "At most ${1} reference audio files"},
	{regexp.MustCompile(`参考视频总时长 ([\d.]+) 秒超过上限 (\d+) 秒`), "Total reference video duration ${1}s exceeds the ${2}s limit"},
	{regexp.MustCompile(`参考音频总时长 ([\d.]+) 秒超过上限 (\d+) 秒`), "Total reference audio duration ${1}s exceeds the ${2}s limit"},
}

// v1ErrorText translates known messages and falls back to English when an
// untranslated message still contains non-Latin text. English provider wording
// passes through untouched.
func v1ErrorText(msg, fallback string) string {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return fallback
	}
	for _, pair := range v1ErrorFragments {
		msg = strings.ReplaceAll(msg, pair[0], pair[1])
	}
	for _, p := range v1ErrorPatterns {
		msg = p.re.ReplaceAllString(msg, p.repl)
	}
	if strings.ContainsFunc(msg, func(r rune) bool {
		return unicode.IsLetter(r) && !unicode.Is(unicode.Latin, r)
	}) {
		return fallback
	}
	return msg
}

// v1Fail maps a service error to the vivid code/HTTP status pair.
func v1Fail(c *gin.Context, err error) {
	switch {
	case errors.Is(err, service.ErrMissingAPIKey), errors.Is(err, service.ErrInvalidAPIKey):
		v1Err(c, http.StatusUnauthorized, "4011", "Invalid API key")
	case errors.Is(err, service.ErrInactiveAPIKey):
		v1Err(c, http.StatusForbidden, "4011", "Invalid API key")
	case errors.Is(err, service.ErrInsufficientFunds):
		v1Err(c, http.StatusBadRequest, "4002", "Insufficient credits")
	case errors.Is(err, service.ErrConcurrencyFull), errors.Is(err, service.ErrUserConcurrencyFull):
		v1Err(c, http.StatusTooManyRequests, "4293", "Concurrency limit reached; wait for running jobs to finish")
	case errors.Is(err, service.ErrVideoJobNotFound):
		v1Err(c, http.StatusBadRequest, "4001", "Job not found")
	case errors.Is(err, service.ErrReferenceTooLarge):
		v1Err(c, http.StatusRequestEntityTooLarge, "4001", "Reference asset exceeds the size limit")
	case errors.Is(err, service.ErrUnknownModel):
		v1Err(c, http.StatusBadRequest, "4001", "Model not found or disabled")
	case errors.Is(err, service.ErrNoProviderAccount):
		v1Err(c, http.StatusBadRequest, "4001", "No available channel for this model, please try again later")
	case errors.Is(err, service.ErrBannedPrompt):
		v1Err(c, http.StatusBadRequest, "4001", "Prompt contains banned content")
	case errors.Is(err, service.ErrUnsupportedParams):
		v1Err(c, http.StatusBadRequest, "4001", v1ErrorText(err.Error(), "Unsupported parameters for this model"))
	case errors.Is(err, service.ErrProviderTemporary), errors.Is(err, service.ErrProviderExecution),
		errors.Is(err, service.ErrProviderAuth):
		v1Err(c, http.StatusInternalServerError, "5001", "Generation temporarily unavailable; credits refunded")
	default:
		v1Err(c, http.StatusBadRequest, "4001", v1ErrorText(err.Error(), "Request failed"))
	}
}

// ---- POST /v1/generate ----

func (h *V1Handler) Generate(c *gin.Context) {
	principal, ok := h.auth(c)
	if !ok {
		return
	}
	var body service.V1JobRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		v1Err(c, http.StatusBadRequest, "4001", "Request body is not valid JSON")
		return
	}
	var ev *model.EventLog
	var err error
	// 重连模式：只带 jobId → 不建新任务，回读该任务并等待终态。
	if body.JobID != nil && strings.TrimSpace(*body.JobID) != "" {
		ev, err = h.v1.JobForUser(c.Request.Context(), principal, *body.JobID)
	} else {
		ev, err = h.v1.CreateJob(c.Request.Context(), principal, body)
	}
	if err != nil {
		v1Fail(c, err)
		return
	}

	wait := 300 * time.Second
	if h := strings.TrimSpace(c.GetHeader("X-Wait-Seconds")); h != "" {
		// Compare in seconds to avoid overflowing time.Duration on huge input.
		if sec, serr := strconv.Atoi(h); serr == nil && sec > 0 && sec <= int(v1MaxWait/time.Second) {
			wait = time.Duration(sec) * time.Second
		}
	}
	// A long NDJSON wait must not outlive a revoked API key. Re-check before
	// every snapshot and on heartbeat (vivid parity).
	authorized := func() bool { return h.v1.KeyActive(c.Request.Context(), principal) }

	c.Writer.Header().Set("Content-Type", "application/x-ndjson")
	c.Writer.Header().Set("Cache-Control", "no-cache, no-transform")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Writer.WriteHeader(http.StatusOK)
	flusher, _ := c.Writer.(http.Flusher)

	writeFrame := func(v *model.EventLog) bool {
		// Re-check after loading the view: a key revoked during a job read must
		// not receive this snapshot. Ending the stream implies nothing about the
		// job itself (it keeps running and remains refundable).
		if !authorized() {
			return false
		}
		frame, _ := json.Marshal(v1JobBody(h.v1, v))
		if _, werr := c.Writer.Write(append(frame, '\n')); werr != nil {
			return false
		}
		if flusher != nil {
			flusher.Flush()
		}
		return true
	}

	// 已终态：直接回终态帧关流。
	if st := service.JobStatus(ev); st == "succeeded" || st == "failed" {
		writeFrame(ev)
		return
	}
	// 连上即回执 jobId（断流后携它重发的凭据）。
	if !writeFrame(ev) {
		return
	}

	deadline := time.Now().Add(wait)
	poll := time.NewTicker(v1PollInterval)
	heartbeat := time.NewTicker(25 * time.Second)
	defer poll.Stop()
	defer heartbeat.Stop()
	for {
		select {
		case <-c.Request.Context().Done():
			return // client gone — the job keeps running; caller may reconnect with jobId
		case <-poll.C:
			latest, lerr := h.v1.JobForUser(c.Request.Context(), principal, ev.ID)
			if lerr != nil || latest == nil {
				continue
			}
			ev = latest
			if st := service.JobStatus(ev); st == "succeeded" || st == "failed" {
				writeFrame(ev)
				return
			}
		case <-heartbeat.C:
			if !authorized() {
				return
			}
			if _, werr := c.Writer.WriteString("\n"); werr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		case <-time.After(time.Until(deadline)):
			writeFrame(ev) // snapshot; client reconnects with jobId
			return
		}
	}
}

// v1JobBody assembles one NDJSON frame (running receipt and terminal frame
// share the shape; succeeded adds result+creditsCharged, failed adds error).
func v1JobBody(v1 *service.V1Service, ev *model.EventLog) map[string]any {
	body := map[string]any{"jobId": ev.ID, "status": service.JobStatus(ev)}
	switch service.JobStatus(ev) {
	case "succeeded":
		body["result"] = v1.JobResultURL(ev)
		body["creditsCharged"] = ev.Cost
	case "failed":
		body["error"] = v1ErrorText(ev.Error, "Generation failed; credits refunded")
		body["refunded"] = true
	}
	return body
}

// ---- POST /v1/uploads ----

func (h *V1Handler) Uploads(c *gin.Context) {
	principal, ok := h.auth(c)
	if !ok {
		return
	}
	var body struct {
		Kind string `json:"kind"`
		Mime string `json:"mime"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		v1Err(c, http.StatusBadRequest, "4001", "Request body is not valid JSON")
		return
	}
	view, err := h.v1.PresignRefUpload(c.Request.Context(), principal, body.Kind, body.Mime)
	if err != nil {
		v1Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, view)
}

// ---- GET /v1/models ----

func (h *V1Handler) Models(c *gin.Context) {
	if _, ok := h.auth(c); !ok {
		return
	}
	items, err := h.v1.SellableModels(c.Request.Context())
	if err != nil {
		v1Err(c, http.StatusInternalServerError, "5001", "Failed to load models")
		return
	}
	c.JSON(http.StatusOK, items)
}

// ---- GET /v1/balance ----

func (h *V1Handler) UserBalance(c *gin.Context) {
	principal, ok := h.auth(c)
	if !ok {
		return
	}
	bal, err := h.v1.UserBalance(c.Request.Context(), principal)
	if err != nil {
		v1Err(c, http.StatusInternalServerError, "5001", "Failed to query balance")
		return
	}
	c.JSON(http.StatusOK, gin.H{"balance": bal})
}

// requestBaseURL derives the scheme+host of the inbound request so the service
// layer can build absolute /images URLs for the session path.
func requestBaseURL(c *gin.Context) string {
	host := c.Request.Host
	if host == "" {
		return ""
	}
	scheme := "http"
	if proto := strings.TrimSpace(c.GetHeader("X-Forwarded-Proto")); proto != "" {
		scheme = strings.ToLower(strings.Split(proto, ",")[0])
	} else if c.Request.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + host
}
