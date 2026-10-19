package translate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"hsoj/internal/problem"
)

type contentRequest struct {
	SourceLanguage string                   `json:"sourceLanguage"`
	TargetLanguage string                   `json:"targetLanguage"`
	Content        problem.LocalizedContent `json:"content"`
	Fields         []string                 `json:"fields"`
	Literals       []readOnlyLiteral        `json:"literals,omitempty"`
}

// Only these prose fields are writable. Sample data, PDF references, the
// statement mode and section order always come from the original content.
func proseFields(content *problem.LocalizedContent) ([]string, map[string]*string) {
	ids := []string{}
	fields := map[string]*string{}
	add := func(id string, text *string) {
		if strings.TrimSpace(*text) != "" {
			ids = append(ids, id)
			fields[id] = text
		}
	}
	add("title", &content.Title)
	add("statement", &content.Statement)
	add("inputSpec", &content.InputSpec)
	add("outputSpec", &content.OutputSpec)
	add("constraints", &content.Constraints)
	for i := range content.Samples {
		add(fmt.Sprintf("samples.%d.explanation", i), &content.Samples[i].Explanation)
	}
	for i := range content.Sections {
		section := &content.Sections[i]
		add(fmt.Sprintf("sections.%d.title", i), &section.Title)
		add(fmt.Sprintf("sections.%d.markdown", i), &section.Markdown)
		if section.Sample != nil {
			add(fmt.Sprintf("sections.%d.sample.explanation", i), &section.Sample.Explanation)
		}
	}
	return ids, fields
}

func (t *Translator) translateContent(ctx context.Context, config Config, job *Job) error {
	if strings.TrimSpace(job.Content.Title) == "" {
		return errors.New("translation source title is empty")
	}
	ids, writable := proseFields(&job.Content)
	request := contentRequest{
		SourceLanguage: job.SourceLanguage, TargetLanguage: job.TargetLanguage,
		Content: problem.CloneContent(job.Content), Fields: ids,
	}
	_, requestFields := proseFields(&request.Content)
	protected := map[string][]readOnlyLiteral{}
	for _, id := range ids {
		masked, literals := protectCodeBlocks(*requestFields[id])
		*requestFields[id] = masked
		protected[id] = literals
		request.Literals = append(request.Literals, literals...)
	}
	data, err := json.Marshal(request)
	if err != nil {
		return err
	}
	brief := translationPrompt + fmt.Sprintf(`

## Structured translation for this request

Source language: %s. Target language: %s.
Translate into the target language, or polish it when both languages are the same.
Chinese terminology examples above apply only when the target is Simplified Chinese.
Read the complete JSON source as context. The "fields" array lists writable prose
paths relative to "content"; numbers in paths are zero-based array indices.
Sample input/output and PDF references are read-only context. Never return, alter,
remove, combine or reorder them. Translate only the requested fields.
Fenced code blocks are replaced by tokens; "literals" contains their read-only
text for context. Copy each token exactly once in its original field and order.
Do not translate the tokens, expand them or wrap them in extra code fences.
Return exactly one JSON object with this shape:
{"fields":[{"id":"title","text":"translated title"}, ...]}
Return every requested id exactly once, with a non-empty translated string.
Do not invent ids, add other keys, surround the JSON with Markdown fences or emit
any other text.
`, job.SourceLanguage, job.TargetLanguage)
	user := buildUserPrompt(brief, string(data))
	var answer string
	if config.Provider == ProviderCodex {
		answer, err = translateViaCodex(ctx, config, user)
	} else {
		answer, err = t.translateText(ctx, config, brief, user)
	}
	if err != nil {
		return err
	}
	var result struct {
		Fields []struct {
			ID   string  `json:"id"`
			Text *string `json:"text"`
		} `json:"fields"`
	}
	decoder := json.NewDecoder(strings.NewReader(answer))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil {
		return fmt.Errorf("invalid translation response: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errors.New("translation response contains trailing content")
	}
	translated := map[string]string{}
	for _, field := range result.Fields {
		if writable[field.ID] == nil || field.Text == nil || strings.TrimSpace(*field.Text) == "" {
			return fmt.Errorf("translation response has an invalid field %q", field.ID)
		}
		if _, duplicate := translated[field.ID]; duplicate {
			return fmt.Errorf("translation response repeats field %q", field.ID)
		}
		text, err := restoreCodeBlocks(*field.Text, protected[field.ID])
		if err != nil {
			return fmt.Errorf("translation field %q: %w", field.ID, err)
		}
		translated[field.ID] = text
	}
	if len(translated) != len(writable) {
		return errors.New("translation response is missing required fields")
	}
	// Validate the whole response before applying anything, including the title.
	for id, text := range translated {
		*writable[id] = text
	}
	job.Content.Title = strings.TrimSpace(job.Content.Title)
	return nil
}
