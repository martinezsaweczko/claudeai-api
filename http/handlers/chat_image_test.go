package handlers

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"net/http"
	"strings"
	"testing"

	"github.com/martinezsaweczko/claudeai-api/services/claude"
)

// testImage encodes a 2x2 image in the given format ("png", "jpeg", "gif").
func testImage(t *testing.T, format string) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	for i := range img.Pix {
		img.Pix[i] = 0xff
	}
	img.Set(0, 0, color.RGBA{R: 0xff, A: 0xff})
	var buf bytes.Buffer
	var err error
	switch format {
	case "png":
		err = png.Encode(&buf, img)
	case "jpeg":
		err = jpeg.Encode(&buf, img, nil)
	case "gif":
		err = gif.Encode(&buf, img, nil)
	default:
		t.Fatalf("unknown format %q", format)
	}
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func dataURL(mediaType string, data []byte) string {
	return "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(data)
}

func imagePart(url string) string {
	return fmt.Sprintf(`{"type":"image_url","image_url":{"url":%q}}`, url)
}

func userParts(parts ...string) string {
	return `{"role":"user","content":[` + strings.Join(parts, ",") + `]}`
}

func TestChatCompletionAcceptsImages(t *testing.T) {
	pngData := testImage(t, "png")
	jpegData := testImage(t, "jpeg")
	gifData := testImage(t, "gif")

	tests := []struct {
		name     string
		body     string
		wantMsgs []claude.Message
	}{
		{
			name:     "text and png image",
			body:     `{"messages":[` + userParts(`{"type":"text","text":"what is this?"}`, imagePart(dataURL("image/png", pngData))) + `]}`,
			wantMsgs: []claude.Message{{Role: "user", Content: "what is this?", Images: []claude.Image{{MediaType: "image/png", Data: pngData}}}},
		},
		{
			name:     "image only, no text",
			body:     `{"messages":[` + userParts(imagePart(dataURL("image/jpeg", jpegData))) + `]}`,
			wantMsgs: []claude.Message{{Role: "user", Images: []claude.Image{{MediaType: "image/jpeg", Data: jpegData}}}},
		},
		{
			name:     "declared type is replaced by the sniffed one",
			body:     `{"messages":[` + userParts(`{"type":"text","text":"x"}`, imagePart(dataURL("image/jpeg", gifData))) + `]}`,
			wantMsgs: []claude.Message{{Role: "user", Content: "x", Images: []claude.Image{{MediaType: "image/gif", Data: gifData}}}},
		},
		{
			name: "detail is ignored and the base64 marker is case-insensitive",
			body: `{"messages":[` + userParts(`{"type":"text","text":"x"}`,
				`{"type":"image_url","image_url":{"url":"data:image/png;BASE64,`+base64.StdEncoding.EncodeToString(pngData)+`","detail":"high"}}`) + `]}`,
			wantMsgs: []claude.Message{{Role: "user", Content: "x", Images: []claude.Image{{MediaType: "image/png", Data: pngData}}}},
		},
		{
			name: "images stay on their own turn in a history",
			body: `{"messages":[` + userParts(`{"type":"text","text":"first"}`, imagePart(dataURL("image/png", pngData))) +
				`,{"role":"assistant","content":"a red pixel"},{"role":"user","content":"and now?"}]}`,
			wantMsgs: []claude.Message{
				{Role: "user", Content: "first", Images: []claude.Image{{MediaType: "image/png", Data: pngData}}},
				{Role: "assistant", Content: "a red pixel"},
				{Role: "user", Content: "and now?"},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			be := &fakeChatBackend{res: claude.Result{Text: "ok"}}
			rec := postChat(newChatTestHandler(t, be, nil), tc.body)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
			}
			if fmt.Sprint(be.req.Messages) != fmt.Sprint(tc.wantMsgs) {
				t.Errorf("messages = %v, want %v", be.req.Messages, tc.wantMsgs)
			}
		})
	}
}

func TestChatCompletionStreamAcceptsImages(t *testing.T) {
	be := &fakeChatBackend{res: claude.Result{Text: "ok"}}
	body := `{"stream":true,"messages":[` + userParts(`{"type":"text","text":"x"}`, imagePart(dataURL("image/png", testImage(t, "png")))) + `]}`
	rec := postChat(newChatTestHandler(t, be, nil), body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	if be.calls != 1 || len(be.req.Messages) != 1 || len(be.req.Messages[0].Images) != 1 {
		t.Fatalf("backend calls=%d req=%v", be.calls, be.req.Messages)
	}
}

func TestChatCompletionRejectsBadImages(t *testing.T) {
	pngURL := dataURL("image/png", testImage(t, "png"))
	tooMany := make([]string, maxImagesPerRequest+1)
	for i := range tooMany {
		tooMany[i] = imagePart(pngURL)
	}

	tests := []struct {
		name     string
		body     string
		wantCode string
	}{
		{"remote https url", `{"messages":[` + userParts(imagePart("https://example.com/cat.png")) + `]}`, "unsupported_image_url"},
		{"file url", `{"messages":[` + userParts(imagePart("file:///etc/passwd")) + `]}`, "unsupported_image_url"},
		{"missing image_url", `{"messages":[` + userParts(`{"type":"image_url"}`) + `]}`, "invalid_image"},
		{"empty url", `{"messages":[` + userParts(imagePart("")) + `]}`, "invalid_image"},
		{"data url without base64", `{"messages":[` + userParts(imagePart("data:image/png,abc")) + `]}`, "invalid_image"},
		{"data url without comma", `{"messages":[` + userParts(imagePart("data:image/png;base64")) + `]}`, "invalid_image"},
		{"invalid base64", `{"messages":[` + userParts(imagePart("data:image/png;base64,!!!")) + `]}`, "invalid_image"},
		{"empty payload", `{"messages":[` + userParts(imagePart("data:image/png;base64,")) + `]}`, "invalid_image"},
		{"not an image", `{"messages":[` + userParts(imagePart(dataURL("image/png", []byte("just some text, not pixels")))) + `]}`, "unsupported_image_type"},
		{"pdf bytes", `{"messages":[` + userParts(imagePart(dataURL("image/png", []byte("%PDF-1.7\n")))) + `]}`, "unsupported_image_type"},
		{"image in assistant message", `{"messages":[{"role":"assistant","content":[` + imagePart(pngURL) + `]},{"role":"user","content":"x"}]}`, "invalid_messages"},
		{"image in system message", `{"messages":[{"role":"system","content":[` + imagePart(pngURL) + `]},{"role":"user","content":"x"}]}`, "invalid_messages"},
		{"too many images", `{"messages":[` + userParts(tooMany...) + `]}`, "too_many_images"},
		{"audio part still rejected", `{"messages":[` + userParts(`{"type":"input_audio"}`) + `]}`, "unsupported_content_type"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			be := &fakeChatBackend{}
			rec := postChat(newChatTestHandler(t, be, nil), tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400, body %s", rec.Code, rec.Body.String())
			}
			e := decodeErr(t, rec)
			if e.Error.Type != "invalid_request_error" || e.Error.Code != tc.wantCode || e.Error.Message == "" {
				t.Errorf("error = %+v, want code %q", e.Error, tc.wantCode)
			}
			if be.calls != 0 {
				t.Errorf("backend called %d times for a rejected request", be.calls)
			}
		})
	}
}

func TestChatCompletionMaxImagesAccepted(t *testing.T) {
	parts := make([]string, maxImagesPerRequest)
	for i := range parts {
		parts[i] = imagePart(dataURL("image/png", testImage(t, "png")))
	}
	be := &fakeChatBackend{res: claude.Result{Text: "ok"}}
	rec := postChat(newChatTestHandler(t, be, nil), `{"messages":[`+userParts(parts...)+`]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	if got := len(be.req.Messages[0].Images); got != maxImagesPerRequest {
		t.Errorf("images = %d, want %d", got, maxImagesPerRequest)
	}
}
