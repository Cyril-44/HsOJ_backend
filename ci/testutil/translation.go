// Package testutil supplies local providers for translation integration tests.
// It never calls a real model or uses production credentials.
package testutil

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"hsoj/internal/problem"
)

type TranslationRequest struct {
	SourceLanguage string                   `json:"sourceLanguage"`
	TargetLanguage string                   `json:"targetLanguage"`
	Content        problem.LocalizedContent `json:"content"`
	Fields         []string                 `json:"fields"`
	Literals       []struct {
		Token string `json:"token"`
		Text  string `json:"text"`
	} `json:"literals,omitempty"`
}

func ReadTranslationRequest(r *http.Request) (TranslationRequest, error) {
	var envelope struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&envelope); err != nil {
		return TranslationRequest{}, err
	}
	if len(envelope.Messages) == 0 {
		return TranslationRequest{}, errors.New("missing translation messages")
	}
	prompt := envelope.Messages[len(envelope.Messages)-1].Content
	start, end := strings.Index(prompt, "<OI_PROBLEM_SOURCE_"), strings.LastIndex(prompt, "\n</OI_PROBLEM_SOURCE_")
	if start < 0 || end < start {
		return TranslationRequest{}, errors.New("missing source delimiters")
	}
	_, source, found := strings.Cut(prompt[start:end], "\n")
	if !found {
		return TranslationRequest{}, errors.New("missing source document")
	}
	var document TranslationRequest
	if err := json.Unmarshal([]byte(source), &document); err != nil {
		return TranslationRequest{}, err
	}
	return document, nil
}

func TranslationReply(w http.ResponseWriter, r *http.Request, text string) error {
	document, err := ReadTranslationRequest(r)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return err
	}
	fields := []map[string]string{}
	for _, id := range document.Fields {
		fields = append(fields, map[string]string{"id": id, "text": text})
	}
	return TranslationFieldsReply(w, fields)
}

func TranslationFieldsReply(w http.ResponseWriter, fields []map[string]string) error {
	answer, err := json.Marshal(map[string]any{"fields": fields})
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(map[string]any{
		"choices": []map[string]any{{"message": map[string]string{"content": string(answer)}}},
	})
}
