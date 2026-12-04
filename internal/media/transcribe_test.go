package media

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTranscriberSuccessAndGroqRouting(t *testing.T) {
	var gotModel, gotAuth, gotFile string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		if err := r.ParseMultipartForm(2 << 20); err != nil {
			t.Fatalf("parse multipart: %v", err)
		}
		gotModel = r.FormValue("model")
		f, hdr, err := r.FormFile("file")
		if err != nil {
			t.Fatalf("form file: %v", err)
		}
		defer f.Close()
		gotFile = hdr.Filename
		data, _ := io.ReadAll(f)
		if string(data) != "fake-ogg-bytes" {
			t.Errorf("unexpected audio payload: %q", string(data))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":" Hello, how can I improve my spoken English? "}`))
	}))
	defer srv.Close()

	tr := Transcriber{
		Client:  srv.Client(),
		BaseURL: srv.URL + "/v1",
		APIKey:  "gsk_placeholder_for_unit_test",
	}
	if !tr.Configured() {
		t.Fatal("expected Transcriber to report Configured=true")
	}
	text, err := tr.Transcribe(context.Background(), []byte("fake-ogg-bytes"), "", "audio/ogg; codecs=opus")
	if err != nil {
		t.Fatalf("Transcribe failed: %v", err)
	}
	if text != "Hello, how can I improve my spoken English?" {
		t.Errorf("got text %q", text)
	}
	if gotModel != defaultGroqSTTModel {
		t.Errorf("expected default groq model %q, got %q", defaultGroqSTTModel, gotModel)
	}
	if gotAuth != "Bearer gsk_placeholder_for_unit_test" {
		t.Errorf("unexpected auth header: %q", gotAuth)
	}
	if gotFile != "voice.ogg" {
		t.Errorf("expected fallback filename voice.ogg, got %q", gotFile)
	}
}

func TestTranscriberUnconfiguredAndHTTPErrorSanitized(t *testing.T) {
	var empty Transcriber
	if empty.Configured() {
		t.Fatal("empty Transcriber should not be Configured")
	}
	if _, err := empty.Transcribe(context.Background(), []byte("abc"), "a.ogg", "audio/ogg"); err == nil {
		t.Fatal("expected error for unconfigured Transcriber")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"invalid key"}`, http.StatusUnauthorized)
	}))
	defer srv.Close()

	tr := Transcriber{
		Client:  srv.Client(),
		BaseURL: srv.URL + "/v1",
		APIKey:  "placeholder_key_value",
	}
	_, err := tr.Transcribe(context.Background(), []byte("abc"), "voice.ogg", "audio/ogg")
	if err == nil {
		t.Fatal("expected error on 401")
	}
	if strings.Contains(err.Error(), srv.URL) || strings.Contains(err.Error(), "placeholder_key_value") {
		t.Errorf("error leaked URL or credential: %v", err)
	}
}

func TestExtractSpeakableText(t *testing.T) {
	raw := "### 口语建议\n你刚才说的 **I very like it** 可以改成更地道的 `I really like it`！\n```python\nprint('ignore code')\n```\n详情参考 [指南](https://example.com/guide) 或 https://example.org/more"
	got := ExtractSpeakableText(raw, 200)
	if strings.Contains(got, "print") || strings.Contains(got, "https://") || strings.Contains(got, "**") {
		t.Fatalf("speakable text still contains markdown/code/url: %q", got)
	}
	if !strings.Contains(got, "I really like it") || !strings.Contains(got, "指南") {
		t.Fatalf("speakable text lost key content: %q", got)
	}
}
