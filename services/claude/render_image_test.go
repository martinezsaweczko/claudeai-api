package claude

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/martinezsaweczko/claudeai-api/config"
)

var (
	imgA = Image{MediaType: "image/png", Data: []byte("png-bytes-A")}
	imgB = Image{MediaType: "image/jpeg", Data: []byte("jpeg-bytes-B")}
)

// decodeStreamInput parses the single stream-json line renderStreamInput
// produces.
func decodeStreamInput(t *testing.T, line string) inputMessage {
	t.Helper()
	if !strings.HasSuffix(line, "\n") || strings.Count(line, "\n") != 1 {
		t.Fatalf("want exactly one JSON line, got %q", line)
	}
	var msg inputMessage
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if msg.Type != "user" || msg.Message.Role != "user" {
		t.Fatalf("type/role = %q/%q", msg.Type, msg.Message.Role)
	}
	return msg
}

func imageBlock(img Image) inputBlock {
	return inputBlock{Type: "image", Source: &imageSource{Type: "base64", MediaType: img.MediaType, Data: base64.StdEncoding.EncodeToString(img.Data)}}
}

func textBlock(s string) inputBlock { return inputBlock{Type: "text", Text: s} }

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRenderStreamInput(t *testing.T) {
	tests := []struct {
		name     string
		messages []Message
		preamble string
		want     []inputBlock
	}{
		{
			name:     "single message: text then image",
			messages: []Message{{Role: RoleUser, Content: "what is this?", Images: []Image{imgA}}},
			want:     []inputBlock{textBlock("what is this?"), imageBlock(imgA)},
		},
		{
			name:     "image only has no text block",
			messages: []Message{{Role: RoleUser, Images: []Image{imgA, imgB}}},
			want:     []inputBlock{imageBlock(imgA), imageBlock(imgB)},
		},
		{
			name:     "preamble goes first",
			messages: []Message{{Role: RoleUser, Content: "q", Images: []Image{imgA}}},
			preamble: "BIG SYSTEM",
			want:     []inputBlock{textBlock("BIG SYSTEM\n\nq"), imageBlock(imgA)},
		},
		{
			name: "history keeps each image after its own turn",
			messages: []Message{
				{Role: RoleUser, Content: "first", Images: []Image{imgA}},
				{Role: RoleAssistant, Content: "a red pixel"},
				{Role: RoleUser, Content: "compare", Images: []Image{imgB}},
			},
			want: []inputBlock{
				textBlock(transcriptHeader + "\n\n[user]\nfirst"),
				imageBlock(imgA),
				textBlock("\n\n[assistant]\na red pixel\n\n[user]\ncompare"),
				imageBlock(imgB),
			},
		},
		{
			name: "history ending in text after an earlier image",
			messages: []Message{
				{Role: RoleUser, Content: "look", Images: []Image{imgA}},
				{Role: RoleAssistant, Content: "ok"},
				{Role: RoleUser, Content: "and?"},
			},
			want: []inputBlock{
				textBlock(transcriptHeader + "\n\n[user]\nlook"),
				imageBlock(imgA),
				textBlock("\n\n[assistant]\nok\n\n[user]\nand?"),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			line, err := renderStreamInput(tt.messages, tt.preamble)
			if err != nil {
				t.Fatal(err)
			}
			got := decodeStreamInput(t, line).Message.Content
			if mustJSON(t, got) != mustJSON(t, tt.want) {
				t.Errorf("blocks =\n%s\nwant\n%s", mustJSON(t, got), mustJSON(t, tt.want))
			}
		})
	}
}

func TestRenderStreamInputRejects(t *testing.T) {
	tests := []struct {
		name     string
		messages []Message
	}{
		{"no messages", nil},
		{"image on assistant", []Message{{Role: RoleAssistant, Content: "a", Images: []Image{imgA}}, {Role: RoleUser, Content: "q"}}},
		{"last is assistant", []Message{{Role: RoleUser, Images: []Image{imgA}}, {Role: RoleAssistant, Content: "a"}}},
		{"blank final user without image", []Message{{Role: RoleUser, Images: []Image{imgA}}, {Role: RoleAssistant, Content: "a"}, {Role: RoleUser, Content: " "}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := renderStreamInput(tt.messages, ""); !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("err = %v, want ErrInvalidRequest", err)
			}
		})
	}
}

// TestInvocationWithImages runs the fake CLI: requests with images switch to
// --input-format stream-json and send the image on stdin, never in argv;
// text-only requests keep the plain-text stdin and no --input-format flag.
func TestInvocationWithImages(t *testing.T) {
	b := newFakeBackend(t, config.ClaudeConfig{}, map[string]string{envScenario: "echo"}, WithWorkDir(t.TempDir()))

	run := func(req Request) (args []string, stdin string) {
		t.Helper()
		res, err := b.Complete(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			Args  []string
			Stdin string
		}
		if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
			t.Fatalf("decode echo: %v", err)
		}
		return out.Args, out.Stdin
	}

	args, stdin := run(Request{Model: "sonnet", Messages: []Message{{Role: RoleUser, Content: "describe", Images: []Image{imgA}}}})
	if i := slices.Index(args, "--input-format"); i < 0 || i+1 >= len(args) || args[i+1] != "stream-json" {
		t.Errorf("args %v lack --input-format stream-json", args)
	}
	encoded := base64.StdEncoding.EncodeToString(imgA.Data)
	for _, a := range args {
		if strings.Contains(a, encoded) || strings.Contains(a, "describe") {
			t.Errorf("prompt or image leaked into argv: %v", args)
		}
	}
	msg := decodeStreamInput(t, stdin)
	if mustJSON(t, msg.Message.Content) != mustJSON(t, []inputBlock{textBlock("describe"), imageBlock(imgA)}) {
		t.Errorf("stdin message = %s", mustJSON(t, msg))
	}

	args, stdin = run(Request{Model: "sonnet", Messages: []Message{{Role: RoleUser, Content: "plain"}}})
	if slices.Contains(args, "--input-format") {
		t.Errorf("text-only request must not set --input-format: %v", args)
	}
	if stdin != "plain" {
		t.Errorf("text-only stdin = %q, want %q", stdin, "plain")
	}
}

func TestCountImages(t *testing.T) {
	msgs := []Message{{Role: RoleUser, Images: []Image{imgA, imgB}}, {Role: RoleAssistant}, {Role: RoleUser, Images: []Image{imgA}}}
	if got := countImages(msgs); got != 3 {
		t.Errorf("countImages = %d, want 3", got)
	}
	if got := countImages(nil); got != 0 {
		t.Errorf("countImages(nil) = %d", got)
	}
}
