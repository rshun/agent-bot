package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/rshun/agent-bot/internal/actions"
	"github.com/rshun/agent-bot/internal/media"
	"github.com/rshun/agent-bot/internal/platform"
)

const (
	VoiceModeAuto  = "auto"
	VoiceModeOn    = "on"
	VoiceModeTutor = "tutor"
	VoiceModeOff   = "off"

	aiSyntheticVoiceNotice = "本功能使用 AI 合成语音，非真人录音。"
	voiceMissingSTTText    = "收到语音消息，但当前实例尚未配置语音识别（请在环境变量配置文件中设置 STT_API_KEY，例如 Groq 或 OpenAI Whisper 接口）。"
	voiceFailedText     = "语音下载或识别失败，请稍后重发。"
)

const tutorSystemGuidance = `[随身口语外教模式已开启]
你现在兼具「自然对话伙伴 + 专业英语口语外教」双重身份：
1. 先自然、地道地回应用户表达的内容，像真实母语朋友一样把话题聊下去（结尾可顺势追问一个简短问题引导用户继续开口）。
2. 如果用户的英文（或中英夹杂表达）存在语法瑕疵、搭配生硬或中式英语，请用简短清晰的「💡 地道表达建议」指出并提供 1～2 句母语者最自然的说法；如果用户说中文想学英文表达，直接给出最地道的英文示范句。
3. 篇幅保持精炼自然，适合手机端阅读与语音跟读。`

func normalizeVoiceMode(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "status", "list":
		return "", true
	case "auto", "default":
		return VoiceModeAuto, true
	case "on", "always", "enable":
		return VoiceModeOn, true
	case "tutor", "coach", "teacher":
		return VoiceModeTutor, true
	case "off", "disable", "text":
		return VoiceModeOff, true
	default:
		return "", false
	}
}

func voiceSettingKey(plat, chatID string) string {
	return "voice_mode:" + plat + ":" + chatID
}

func (s *Service) voiceMode(ctx context.Context, plat, chatID string) string {
	if s.Store == nil || plat == "" || chatID == "" {
		return VoiceModeAuto
	}
	val, ok, err := s.Store.Setting(ctx, voiceSettingKey(plat, chatID))
	if err != nil || !ok {
		return VoiceModeAuto
	}
	if norm, valid := normalizeVoiceMode(val); valid && norm != "" {
		return norm
	}
	return VoiceModeAuto
}

func (s *Service) setVoiceMode(ctx context.Context, plat, chatID, mode string) error {
	if s.Store == nil {
		return nil
	}
	return s.Store.PutSetting(ctx, voiceSettingKey(plat, chatID), mode)
}

func voiceModeLabel(mode string) string {
	switch mode {
	case VoiceModeOn:
		return "常开语音对讲 (on：每轮回答均附带语音条)"
	case VoiceModeTutor:
		return "随身口语外教 (tutor：纠错指导 + 地道语音示范)"
	case VoiceModeOff:
		return "纯文字回复 (off：收到语音仅转写并文字作答)"
	default:
		return "智能双向对讲 (auto：发语音自动文字+语音双回，发文字回文字)"
	}
}

func (s *Service) sttStatusLine() string {
	switch {
	case s.Transcriber != nil && s.Transcriber.Configured():
		return "已就绪（Whisper 语音识别接口）"
	case s.engineName() == "antigravity":
		return "已就绪（Antigravity 原生音频直读）"
	default:
		return "未配置 STT_API_KEY（出站语音可用；入站语音需配置 STT_API_KEY）"
	}
}

func (s *Service) ttsStatusLine() string {
	if s.MediaDir == "" {
		return "关闭（未配置媒体缓存目录）"
	}
	if s.synthesizer().TTSConfigured() {
		return "已就绪（标准 OpenAI 兼容 TTS 接口）"
	}
	return "未配置 TTS_API_KEY（句子语音关闭；仅英文单词词典发音可用）"
}

func (s *Service) voiceCommand(ctx context.Context, in platform.Inbound, arg string) (string, [][]platform.Button, error) {
	target, valid := normalizeVoiceMode(arg)
	cur := s.voiceMode(ctx, in.Platform, in.ChatID)
	if !valid {
		return "用法：/voice [auto|on|tutor|off]\n- auto：发语音时自动「文字+语音」双回（需配置 TTS_API_KEY）\n- on：每轮对话均附带语音条（需配置 TTS_API_KEY）\n- tutor：开启随身英语口语外教（纠错指导 + 配置 TTS_API_KEY 时附语音示范）\n- off：仅文字回复", voiceModeButtons(cur), nil
	}
	if target != "" {
		if err := s.setVoiceMode(ctx, in.Platform, in.ChatID, target); err != nil {
			return "", nil, err
		}
		cur = target
	}
	var b strings.Builder
	if target != "" {
		fmt.Fprintf(&b, "已切换语音模式：%s\n", voiceModeLabel(cur))
	} else {
		fmt.Fprintf(&b, "当前语音模式：%s\n", voiceModeLabel(cur))
	}
	fmt.Fprintf(&b, "- 入站语音识别：%s\n", s.sttStatusLine())
	fmt.Fprintf(&b, "- 出站语音合成：%s", s.ttsStatusLine())
	if cur != VoiceModeOff {
		fmt.Fprintf(&b, "\n%s", aiSyntheticVoiceNotice)
	}
	return b.String(), voiceModeButtons(cur), nil
}

func (s *Service) tutorCommand(ctx context.Context, in platform.Inbound, arg string) (string, [][]platform.Button, error) {
	clean := strings.ToLower(strings.TrimSpace(arg))
	cur := s.voiceMode(ctx, in.Platform, in.ChatID)
	var next string
	switch clean {
	case "", "on", "start", "enable":
		if clean == "" && cur == VoiceModeTutor {
			next = VoiceModeAuto
		} else {
			next = VoiceModeTutor
		}
	case "off", "stop", "disable":
		next = VoiceModeAuto
	default:
		return "用法：/tutor [on|off]（快捷开启或退出随身英语口语外教模式）", voiceModeButtons(cur), nil
	}
	if err := s.setVoiceMode(ctx, in.Platform, in.ChatID, next); err != nil {
		return "", nil, err
	}
	if next == VoiceModeTutor {
		return "🎓 已开启随身口语外教模式！直接发英语语音或文字和我聊，我会自然陪练、顺手指出更地道的表达并附上语音示范。（发 /tutor off 退出）\n" + aiSyntheticVoiceNotice, voiceModeButtons(next), nil
	}
	return "已退出随身口语外教模式，恢复默认智能语音模式（auto）。", voiceModeButtons(next), nil
}

type voicePrepResult struct {
	transcripts []string
	audioFiles  []uploadedFile
	readDirs    []string
	failure     string
	unhandled   bool
}

func (s *Service) prepareInboundVoices(ctx context.Context, in platform.Inbound) voicePrepResult {
	if len(in.Voices) == 0 {
		return voicePrepResult{}
	}
	timeout := s.ImageLoadTimeout
	if timeout <= 0 {
		timeout = defaultImageLoadTimeout
	}
	dlCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	hasExternalSTT := s.Transcriber != nil && s.Transcriber.Configured()
	isNativeAudioEngine := s.engineName() == "antigravity"
	if !hasExternalSTT && !isNativeAudioEngine {
		if in.IsGroup {
			return voicePrepResult{unhandled: true}
		}
		return voicePrepResult{failure: voiceMissingSTTText}
	}

	var res voicePrepResult
	for i, v := range in.Voices {
		if v.Load == nil {
			return voicePrepResult{failure: voiceFailedText}
		}
		data, err := v.Load(dlCtx)
		switch {
		case errors.Is(err, platform.ErrFileTooLarge):
			return voicePrepResult{failure: fileTooLargeText}
		case err != nil:
			slog.Warn("voice download failed", "platform", in.Platform, "chat", in.ChatID, "err", safeErr(err))
			return voicePrepResult{failure: voiceFailedText}
		case len(data) > platform.MaxFileBytes:
			return voicePrepResult{failure: fileTooLargeText}
		}

		if hasExternalSTT {
			txt, sttErr := s.Transcriber.Transcribe(dlCtx, data, v.Name, v.MIME)
			if sttErr != nil {
				if isNativeAudioEngine {
					// Graceful fallback to Antigravity native audio file reading if STT endpoint fails.
					uf, dir, saveErr := s.saveVoiceForNativeRead(in, v, data, i)
					if saveErr == nil {
						res.audioFiles = append(res.audioFiles, uf)
						res.readDirs = appendUniqueString(res.readDirs, dir)
						continue
					}
				}
				slog.Warn("voice transcription failed", "platform", in.Platform, "chat", in.ChatID, "err", safeErr(sttErr))
				return voicePrepResult{failure: sttErr.Error()}
			}
			res.transcripts = append(res.transcripts, txt)
			continue
		}

		uf, dir, saveErr := s.saveVoiceForNativeRead(in, v, data, i)
		if saveErr != nil {
			slog.Error("save voice file failed", "err", saveErr)
			return voicePrepResult{failure: voiceFailedText}
		}
		res.audioFiles = append(res.audioFiles, uf)
		res.readDirs = appendUniqueString(res.readDirs, dir)
	}
	return res
}

func (s *Service) saveVoiceForNativeRead(in platform.Inbound, v platform.Attachment, data []byte, idx int) (uploadedFile, string, error) {
	chatDir := filepath.Join(s.uploadRoot(), sanitizeSegment(in.Platform+"-"+in.ChatID))
	if abs, err := filepath.Abs(chatDir); err == nil {
		chatDir = abs
	}
	if err := os.MkdirAll(chatDir, 0o750); err != nil {
		return uploadedFile{}, "", err
	}
	ext := filepath.Ext(sanitizeUploadName(v.Name))
	if ext == "" {
		ext = ".ogg"
	}
	name := fmt.Sprintf("voice_%d_%d%s", time.Now().UnixMilli(), idx+1, ext)
	dest := filepath.Join(chatDir, name)
	if err := os.WriteFile(dest, data, 0o640); err != nil {
		return uploadedFile{}, "", err
	}
	return uploadedFile{Name: name, Path: dest}, chatDir, nil
}

func formatVoicePrompt(userCaption string, vp voicePrepResult) string {
	var b strings.Builder
	if len(vp.transcripts) > 0 {
		b.WriteString("[用户发送了语音消息，识别内容如下]\n")
		b.WriteString(strings.Join(vp.transcripts, "\n"))
		b.WriteString("\n[语音内容结束]")
		if strings.TrimSpace(userCaption) != "" {
			b.WriteString("\n\n补充文字：" + strings.TrimSpace(userCaption))
		}
		return b.String()
	}
	for _, f := range vp.audioFiles {
		fmt.Fprintf(&b, "[用户发送了语音音频文件: %s — 请直接读取并听取其中的语音内容后作答]\n", f.Path)
	}
	if strings.TrimSpace(userCaption) != "" {
		b.WriteString("\n" + strings.TrimSpace(userCaption))
	}
	return strings.TrimSpace(b.String())
}

func withTutorGuidance(prompt string, mode string) string {
	if mode != VoiceModeTutor {
		return prompt
	}
	return tutorSystemGuidance + "\n\n" + prompt
}

func hasAudioQueued(files []actions.File) bool {
	for _, f := range files {
		switch strings.ToLower(filepath.Ext(f.Name)) {
		case ".mp3", ".ogg", ".wav", ".m4a", ".flac":
			return true
		}
	}
	return false
}

func preferTutorAccent(text, mode string) string {
	if mode != VoiceModeTutor {
		return ""
	}
	latin, han := 0, 0
	for _, r := range text {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
			latin++
		case unicode.In(r, unicode.Han):
			han++
		}
	}
	if latin > han*2 {
		return "en-US"
	}
	return ""
}

func (s *Service) maybeAppendVoiceReply(ctx context.Context, in platform.Inbound, out platform.Replier, reply string, quiet bool, hadInboundVoice bool, files []actions.File) []actions.File {
	if quiet || strings.TrimSpace(reply) == "" || reply == emptyReplyText || s.MediaDir == "" {
		return files
	}
	syn := s.synthesizer()
	if !syn.TTSConfigured() {
		return files
	}
	sender, ok := out.(platform.FileSender)
	if !ok {
		return files
	}
	if hasAudioQueued(files) {
		return files
	}
	mode := s.voiceMode(ctx, in.Platform, in.ChatID)
	shouldSpeak := mode == VoiceModeOn || mode == VoiceModeTutor || (mode == VoiceModeAuto && hadInboundVoice)
	if !shouldSpeak {
		return files
	}
	speakText := media.ExtractSpeakableText(reply, 450)
	if speakText == "" {
		return files
	}
	ttsCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	langHint := preferTutorAccent(speakText, mode)
	res, err := s.synthesizer().Synthesize(ttsCtx, s.MediaDir, speakText, langHint)
	if err != nil || res.Size <= 0 || res.Size > sender.FileLimit() {
		if err != nil {
			slog.Warn("auto voice reply synthesis skipped", "chat", in.ChatID, "err", safeErr(err))
		}
		return files
	}
	return append(files, actions.File{
		Path:    res.Path,
		Name:    res.Name,
		Caption: fmt.Sprintf("🔊 %s (%s)", res.Title, res.Lang),
		Size:    res.Size,
	})
}

func appendUniqueString(list []string, item string) []string {
	item = strings.TrimSpace(item)
	if item == "" {
		return list
	}
	for _, s := range list {
		if s == item {
			return list
		}
	}
	return append(list, item)
}
