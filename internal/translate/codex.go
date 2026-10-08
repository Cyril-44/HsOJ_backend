package translate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// ProviderCodex runs the local `codex` CLI as the translation engine:
// the full prompt rides on stdin, the answer streams back on stdout
// (`-o /tmp/result.md` also captures the final message on disk).
const ProviderCodex = "codex"

// codexTimeout bounds one codex invocation (long statements reason slowly).
const codexTimeout = 10 * time.Minute

// translateViaCodex runs `codex exec` with the house prompt on stdin and
// returns the trimmed stdout. Model comes from config.Model (default
// gpt-6-luna); extra CLI args may be passed via config.BaseURL as a shell-free
// argument string (empty for none).
func translateViaCodex(ctx context.Context, config Config, user string) (string, error) {
	binary, err := exec.LookPath("codex")
	if err != nil {
		return "", errors.New("local codex CLI is not installed on the server")
	}
	ctx, cancel := context.WithTimeout(ctx, codexTimeout)
	defer cancel()
	outFile, err := os.CreateTemp("", "hsoj-codex-*.md")
	if err != nil {
		return "", err
	}
	defer os.Remove(outFile.Name())
	if err := outFile.Close(); err != nil {
		return "", err
	}
	model := strings.TrimSpace(config.Model)
	if model == "" {
		model = "gpt-6-luna"
	}
	args := []string{
		"-m", model,
		"--config", `model_reasoning_effort="low"`,
		"exec",
		"--skip-git-repo-check",
		"--sandbox", "read-only",
		"--ephemeral",
		"-o", outFile.Name(),
		"-",
	}
	if strings.TrimSpace(config.BaseURL) != "" {
		args = append(strings.Fields(config.BaseURL), args...)
	}
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Stdin = strings.NewReader(user)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		cause := strings.TrimSpace(stderr.String())
		if cause == "" {
			cause = strings.TrimSpace(stdout.String())
		}
		if ctx.Err() != nil {
			return "", fmt.Errorf("codex timed out after %s", codexTimeout)
		}
		if cause != "" {
			return "", fmt.Errorf("codex exec failed: %s: %s", err, truncateRunes(cause, 400))
		}
		return "", fmt.Errorf("codex exec failed: %w", err)
	}
	answer := strings.TrimSpace(stdout.String())
	if answer == "" {
		// stdout 有流式日志但最终答案只在 -o 文件里的情形。
		if data, readErr := os.ReadFile(outFile.Name()); readErr == nil {
			answer = strings.TrimSpace(string(data))
		}
	}
	if answer == "" {
		return "", errors.New("codex produced no output")
	}
	return stripCodexWrappers(answer), nil
}

// stripCodexWrappers removes the thin wrappers codex sometimes adds around
// the final message (fences, "AI assistant" headers) so the applied branch
// stays pure Markdown.
func stripCodexWrappers(text string) string {
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "```") {
		if _, rest, found := strings.Cut(text, "\n"); found {
			text = rest
		}
		if idx := strings.LastIndex(text, "```"); idx >= 0 {
			text = text[:idx]
		}
		text = strings.TrimSpace(text)
	}
	for _, prefix := range []string{"翻译如下", "以下是中文翻译", "题目翻译"} {
		if strings.HasPrefix(text, prefix) {
			if _, rest, found := strings.Cut(text, "\n"); found {
				text = strings.TrimSpace(rest)
			}
		}
	}
	return text
}

func truncateRunes(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n]) + "…"
}

var _ = filepath.Join
