package claude

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/martinezsaweczko/claudeai-api/config"
)

// maxSystemArgBytes is the largest system prompt passed via argv. Linux limits
// a single argv string to 128 KiB; larger prompts are moved into the stdin
// transcript instead.
const maxSystemArgBytes = 100 << 10

const defaultSystemPrompt = "You are a helpful assistant."

// skillsHint is appended to the system prompt when skills are active. The model
// decides on its own whether to call the Skill tool, and in practice skips it
// on plain prompts, so the hint states the expectation explicitly.
const skillsHint = "You have skills available through the Skill tool. Use a skill whenever its description matches the user's request."

// webHint is appended to the system prompt when web tools are active. Giving
// the model the capability is not enough: without an explicit expectation it
// answers recent-events questions from memory.
const webHint = "You can search the web for current information. Do so for recent events, news, scores, prices or anything after your knowledge cutoff, and cite your sources."

const transcriptHeader = "Below is the conversation so far. Reply only with the assistant's next message, without any role label."

// renderPrompt flattens the OpenAI-style history into the text sent on stdin.
// A single user message is passed verbatim; longer histories become a labelled
// transcript ending with the final user turn. Role labels are plain text, so a
// message that imitates them can only confuse the model, never the process.
func renderPrompt(messages []Message) (string, error) {
	if err := validateMessages(messages); err != nil {
		return "", err
	}
	last := messages[len(messages)-1]
	if len(messages) == 1 {
		return last.Content, nil
	}

	var b strings.Builder
	b.WriteString(transcriptHeader)
	for _, m := range messages {
		b.WriteString("\n\n[")
		b.WriteString(m.Role)
		b.WriteString("]\n")
		b.WriteString(m.Content)
	}
	return b.String(), nil
}

// validateMessages checks the roles and that the history ends with a user
// message that has text or at least one image. Images on assistant messages
// are rejected.
func validateMessages(messages []Message) error {
	if len(messages) == 0 {
		return fmt.Errorf("%w: no messages", ErrInvalidRequest)
	}
	for _, m := range messages {
		if m.Role != RoleUser && m.Role != RoleAssistant {
			return fmt.Errorf("%w: unsupported role %q", ErrInvalidRequest, m.Role)
		}
		if m.Role != RoleUser && len(m.Images) > 0 {
			return fmt.Errorf("%w: images are only allowed on user messages", ErrInvalidRequest)
		}
	}
	last := messages[len(messages)-1]
	if last.Role != RoleUser || (strings.TrimSpace(last.Content) == "" && len(last.Images) == 0) {
		return fmt.Errorf("%w: the last message must be a non-empty user message", ErrInvalidRequest)
	}
	return nil
}

// countImages returns the number of images in the history.
func countImages(messages []Message) int {
	n := 0
	for _, m := range messages {
		n += len(m.Images)
	}
	return n
}

// inputBlock is a content block of a stream-json user message (Anthropic
// Messages API shape).
type inputBlock struct {
	Type   string       `json:"type"`
	Text   string       `json:"text,omitempty"`
	Source *imageSource `json:"source,omitempty"`
}

type imageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

type inputMessage struct {
	Type    string `json:"type"`
	Message struct {
		Role    string       `json:"role"`
		Content []inputBlock `json:"content"`
	} `json:"message"`
}

// renderStreamInput builds the stdin of a run with images: one stream-json
// user message (one JSON line) for --input-format stream-json. The text is
// the same as renderPrompt produces (preamble first, if any), split so that
// each message's images follow that message's text. Verified against the real
// CLI, including --include-partial-messages (see the package doc).
func renderStreamInput(messages []Message, preamble string) (string, error) {
	if err := validateMessages(messages); err != nil {
		return "", err
	}
	var blocks []inputBlock
	var text strings.Builder
	text.WriteString(preamble)
	sep := func() {
		if text.Len() > 0 {
			text.WriteString("\n\n")
		}
	}
	flush := func() {
		if strings.TrimSpace(text.String()) != "" {
			blocks = append(blocks, inputBlock{Type: "text", Text: text.String()})
		}
		text.Reset()
	}
	single := len(messages) == 1
	if !single {
		sep()
		text.WriteString(transcriptHeader)
	}
	for _, m := range messages {
		if single {
			if m.Content != "" {
				sep()
				text.WriteString(m.Content)
			}
		} else {
			text.WriteString("\n\n[")
			text.WriteString(m.Role)
			text.WriteString("]\n")
			text.WriteString(m.Content)
		}
		if len(m.Images) == 0 {
			continue
		}
		flush()
		for _, img := range m.Images {
			blocks = append(blocks, inputBlock{Type: "image", Source: &imageSource{
				Type:      "base64",
				MediaType: img.MediaType,
				Data:      base64.StdEncoding.EncodeToString(img.Data),
			}})
		}
	}
	flush()

	var msg inputMessage
	msg.Type = "user"
	msg.Message.Role = RoleUser
	msg.Message.Content = blocks
	line, err := json.Marshal(msg)
	if err != nil {
		return "", fmt.Errorf("%w: encoding input: %v", ErrInvalidRequest, err)
	}
	return string(line) + "\n", nil
}

// buildArgs returns the CLI arguments (the prompt is sent on stdin). Every flag
// was verified against `claude --help` and real calls (see the package doc).
//
// With skills=false every tool, setting source and slash command is disabled.
// With skills=true only the Skill tool is allowed and the project setting
// source is loaded; the working directory is the skills snapshot, which holds
// nothing but .claude/skills (no settings, hooks, agents or commands), and
// --disable-slash-commands is dropped because it also disables skills.
//
// web is a config.Web* mode. WebSearch and WebFetch are added to --tools and,
// because a headless run has no approval surface and denies any tool that is
// not pre-approved, to --allowedTools (verified: --tools alone is denied).
func buildArgs(model, system string, skills bool, web string) []string {
	sources := ""
	var tools []string
	if skills {
		tools, sources = append(tools, skillToolName), "project"
	}
	webTools := webToolNames(web)
	tools = append(tools, webTools...)
	args := []string{
		"-p",
		"--output-format", "stream-json",
		"--verbose",
		"--include-partial-messages",
		"--tools", strings.Join(tools, ","),
	}
	if len(webTools) > 0 {
		args = append(args, "--allowedTools", strings.Join(webTools, ","))
	}
	args = append(args,
		"--no-session-persistence",
		"--model", model,
		"--system-prompt", system,
		// Isolation: do not load the host's user/project settings, hooks, MCP
		// servers or Chrome integration into chat requests.
		"--setting-sources", sources,
		"--strict-mcp-config",
	)
	if !skills {
		args = append(args, "--disable-slash-commands")
	}
	return append(args, "--no-chrome", "--permission-prompts", "none")
}

// Web tool names understood by the CLI.
const (
	webSearchToolName = "WebSearch"
	webFetchToolName  = "WebFetch"
)

// webToolNames returns the CLI web tools a config.Web* mode enables. Unknown
// and empty modes enable nothing.
func webToolNames(web string) []string {
	switch web {
	case config.WebSearch:
		return []string{webSearchToolName}
	case config.WebFull:
		return []string{webSearchToolName, webFetchToolName}
	}
	return nil
}

// composeSystem appends the skills and web hints, in that order, to the system
// prompt according to the active capabilities.
func composeSystem(system string, skills bool, web string) string {
	if skills {
		system += "\n\n" + skillsHint
	}
	if len(webToolNames(web)) > 0 {
		system += "\n\n" + webHint
	}
	return system
}

// filterEnv removes variables that override the subscription login and, when a
// token is configured, sets CLAUDE_CODE_OAUTH_TOKEN explicitly.
func filterEnv(env []string, oauthToken string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		key, _, _ := strings.Cut(kv, "=")
		if key == "ANTHROPIC_API_KEY" || key == "ANTHROPIC_AUTH_TOKEN" {
			continue
		}
		if oauthToken != "" && key == "CLAUDE_CODE_OAUTH_TOKEN" {
			continue
		}
		out = append(out, kv)
	}
	if oauthToken != "" {
		out = append(out, "CLAUDE_CODE_OAUTH_TOKEN="+oauthToken)
	}
	return slices.Clip(out)
}
