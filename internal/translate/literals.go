package translate

import (
	"errors"
	"strings"

	"github.com/google/uuid"
)

type readOnlyLiteral struct {
	Token string `json:"token"`
	Text  string `json:"text"`
}

// Protect complete Markdown fences, including their whitespace and line
// endings. The model sees the original block as context but cannot rewrite it.
func protectCodeBlocks(markdown string) (string, []readOnlyLiteral) {
	lines := strings.SplitAfter(markdown, "\n")
	var masked strings.Builder
	var literals []readOnlyLiteral
	for i := 0; i < len(lines); i++ {
		line := fenceLine(lines[i])
		char, width := fencePrefix(line)
		if width < 3 || char == '`' && strings.Contains(line[width:], "`") {
			masked.WriteString(lines[i])
			continue
		}
		end := i + 1
		for ; end < len(lines); end++ {
			closing := fenceLine(lines[end])
			closingChar, closingWidth := fencePrefix(closing)
			if closingChar == char && closingWidth >= width && strings.TrimSpace(closing[closingWidth:]) == "" {
				end++
				break
			}
		}
		literal := readOnlyLiteral{
			Token: "__HSOJ_LITERAL_" + uuid.NewString() + "__",
			Text:  strings.Join(lines[i:end], ""),
		}
		literals = append(literals, literal)
		masked.WriteString(literal.Token)
		// Keep the token on its own line, so following prose stays separate.
		if strings.HasSuffix(literal.Text, "\n") {
			masked.WriteByte('\n')
		}
		i = end - 1
	}
	return masked.String(), literals
}

func fenceLine(line string) string {
	line = strings.TrimRight(line, "\r\n")
	indent := len(line) - len(strings.TrimLeft(line, " "))
	if indent > 3 {
		return ""
	}
	return line[indent:]
}

func fencePrefix(line string) (byte, int) {
	if len(line) == 0 || line[0] != '`' && line[0] != '~' {
		return 0, 0
	}
	width := 1
	for width < len(line) && line[width] == line[0] {
		width++
	}
	return line[0], width
}

func restoreCodeBlocks(text string, literals []readOnlyLiteral) (string, error) {
	lastPosition := -1
	for _, literal := range literals {
		position := strings.Index(text, literal.Token)
		if position < lastPosition || strings.Count(text, literal.Token) != 1 {
			return "", errors.New("translation omitted, duplicated or reordered a code block")
		}
		lastPosition = position
	}
	for _, literal := range literals {
		// The separator belongs to the original block's trailing newline.
		text = strings.Replace(text, literal.Token+"\r\n", literal.Text, 1)
		text = strings.Replace(text, literal.Token+"\n", literal.Text, 1)
		text = strings.Replace(text, literal.Token, literal.Text, 1)
	}
	_, restored := protectCodeBlocks(text)
	if len(restored) != len(literals) {
		return "", errors.New("translation changed code block boundaries")
	}
	for i, literal := range literals {
		if restored[i].Text != literal.Text {
			return "", errors.New("translation changed code block boundaries")
		}
	}
	return text, nil
}
