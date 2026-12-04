package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	defaultOpenAISTTBaseURL = "https://api.openai.com/v1"
	defaultGroqSTTBaseURL   = "https://api.groq.com/openai/v1"
	defaultOpenAISTTModel   = "whisper-1"
	defaultGroqSTTModel     = "whisper-large-v3-turbo"
	maxSTTResponseBytes     = 1 << 20
	maxSpeakableAutoRunes   = 460
)

var (
	reFencedCodeBlock = regexp.MustCompile("(?s)```.*?```")
	reInlineCode      = regexp.MustCompile("`([^`]+)`")
	reMarkdownImg     = regexp.MustCompile(`!\[[^\]]*\]\([^)]+\)`)
	reMarkdownURL     = regexp.MustCompile(`\[([^\]]+)\]\([^)]+\)`)
	reRawHTTPURL      = regexp.MustCompile(`https?://\S+`)
	reHeadingPrefix   = regexp.MustCompile(`(?m)^\s*#{1,6}\s+`)
	reBulletPrefix    = regexp.MustCompile(`(?m)^\s*[-*+]\s+`)
	reQuotePrefix     = regexp.MustCompile(`(?m)^\s*>\s?`)
)

// Transcriber converts user voice notes into text via an OpenAI-compatible
// /v1/audio/transcriptions endpoint (such as OpenAI Whisper, Groq Whisper, or local faster-whisper).
type Transcriber struct {
	Client   *http.Client
	BaseURL  string
	APIKey   string
	Model    string
	Language string
}

// Configured reports whether external HTTP speech-to-text is ready to run.
// Either an APIKey (for cloud providers) or an explicit BaseURL (for local keyless Whisper servers) enables it.
func (t Transcriber) Configured() bool {
	return strings.TrimSpace(t.APIKey) != "" || strings.TrimSpace(t.BaseURL) != ""
}

func (t Transcriber) endpoint() string {
	base := strings.TrimSpace(t.BaseURL)
	if base == "" {
		if strings.HasPrefix(strings.TrimSpace(t.APIKey), "gsk_") {
			base = defaultGroqSTTBaseURL
		} else {
			base = defaultOpenAISTTBaseURL
		}
	}
	base = strings.TrimRight(base, "/")
	if strings.HasSuffix(strings.ToLower(base), "/audio/transcriptions") {
		return base
	}
	return base + "/audio/transcriptions"
}

func (t Transcriber) modelName() string {
	if m := strings.TrimSpace(t.Model); m != "" {
		return m
	}
	ep := strings.ToLower(t.endpoint())
	if strings.Contains(ep, "groq.com") || strings.HasPrefix(strings.TrimSpace(t.APIKey), "gsk_") {
		return defaultGroqSTTModel
	}
	return defaultOpenAISTTModel
}

func (t Transcriber) httpClient() *http.Client {
	if t.Client != nil {
		return t.Client
	}
	return &http.Client{Timeout: 60 * time.Second}
}

// Transcribe uploads audio bytes to the configured Whisper-compatible transcription endpoint.
// Errors returned by Transcribe never include raw URLs or credentials.
func (t Transcriber) Transcribe(ctx context.Context, audio []byte, filename, mimeType string) (string, error) {
	if !t.Configured() {
		return "", errors.New("语音识别服务未配置。")
	}
	if len(audio) == 0 {
		return "", errors.New("语音内容为空。")
	}
	name := sanitizeAudioFilename(filename, mimeType)
	contentType := normalizeAudioMIME(mimeType, name)

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	partHeader := make(textproto.MIMEHeader)
	partHeader.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, name))
	partHeader.Set("Content-Type", contentType)
	part, err := mw.CreatePart(partHeader)
	if err != nil {
		return "", errors.New("构建语音识别请求失败。")
	}
	if _, err := part.Write(audio); err != nil {
		return "", errors.New("写入语音数据失败。")
	}
	if err := mw.WriteField("model", t.modelName()); err != nil {
		return "", errors.New("构建语音识别参数失败。")
	}
	if err := mw.WriteField("response_format", "json"); err != nil {
		return "", errors.New("构建语音识别参数失败。")
	}
	if lang := strings.TrimSpace(t.Language); lang != "" {
		_ = mw.WriteField("language", lang)
	}
	if err := mw.Close(); err != nil {
		return "", errors.New("封装语音识别请求失败。")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.endpoint(), &body)
	if err != nil {
		return "", errors.New("语音识别接口地址配置无效。")
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Accept", "application/json")
	if key := strings.TrimSpace(t.APIKey); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}

	resp, err := t.httpClient().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", errors.New("语音识别网络请求失败，请稍后重试。")
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxSTTResponseBytes))
	if err != nil {
		return "", errors.New("读取语音识别结果失败。")
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("语音识别服务返回异常（HTTP %d）。", resp.StatusCode)
	}

	var parsed struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		// Fallback for plain-text responses from custom Whisper servers.
		plain := strings.TrimSpace(string(raw))
		if plain != "" && !strings.HasPrefix(plain, "<") && !strings.HasPrefix(plain, "{") {
			return plain, nil
		}
		return "", errors.New("解析语音识别结果失败。")
	}
	text := strings.TrimSpace(parsed.Text)
	if text == "" {
		return "", errors.New("未识别到清晰的语音内容，请靠近麦克风重发。")
	}
	return text, nil
}

func sanitizeAudioFilename(name, mimeType string) string {
	base := filepath.Base(strings.TrimSpace(name))
	var clean strings.Builder
	for _, r := range base {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			clean.WriteRune(r)
		}
	}
	out := strings.Trim(clean.String(), "._-")
	ext := strings.ToLower(filepath.Ext(out))
	if ext == "" {
		ext = audioExtForMIME(mimeType)
		if out == "" {
			out = "voice"
		}
		out += ext
	}
	return out
}

func audioExtForMIME(mimeType string) string {
	m := strings.ToLower(strings.TrimSpace(strings.SplitN(mimeType, ";", 2)[0]))
	switch m {
	case "audio/ogg", "application/ogg", "audio/opus":
		return ".ogg"
	case "audio/mpeg", "audio/mp3":
		return ".mp3"
	case "audio/mp4", "audio/m4a", "audio/x-m4a", "audio/aac":
		return ".m4a"
	case "audio/wav", "audio/x-wav", "audio/wave":
		return ".wav"
	case "audio/webm":
		return ".webm"
	case "audio/flac":
		return ".flac"
	default:
		return ".ogg"
	}
}

func normalizeAudioMIME(mimeType, filename string) string {
	m := strings.ToLower(strings.TrimSpace(strings.SplitN(mimeType, ";", 2)[0]))
	if strings.HasPrefix(m, "audio/") {
		return m
	}
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".mp3":
		return "audio/mpeg"
	case ".m4a":
		return "audio/mp4"
	case ".wav":
		return "audio/wav"
	case ".webm":
		return "audio/webm"
	case ".flac":
		return "audio/flac"
	default:
		return "audio/ogg"
	}
}

// ExtractSpeakableText strips markdown formatting, code blocks, and raw URLs from an assistant
// reply and clips it at a natural sentence boundary so TTS synthesis sounds clean and natural.
func ExtractSpeakableText(reply string, maxRunes int) string {
	if maxRunes <= 0 || maxRunes > maxPronounceRunes {
		maxRunes = maxSpeakableAutoRunes
	}
	s := reFencedCodeBlock.ReplaceAllString(reply, " ")
	s = reMarkdownImg.ReplaceAllString(s, " ")
	s = reMarkdownURL.ReplaceAllString(s, "$1")
	s = reRawHTTPURL.ReplaceAllString(s, " ")
	s = reInlineCode.ReplaceAllString(s, "$1")
	s = reHeadingPrefix.ReplaceAllString(s, "")
	s = reBulletPrefix.ReplaceAllString(s, "")
	s = reQuotePrefix.ReplaceAllString(s, "")
	s = strings.NewReplacer("**", "", "__", "", "~~", "", "*", "").Replace(s)
	s = strings.Join(strings.Fields(s), " ")
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	cut := findClauseBreak(runes[:maxRunes])
	return strings.TrimSpace(string(runes[:cut]))
}
