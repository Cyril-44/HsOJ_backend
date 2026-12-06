package problem

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCommunicationModeAssetsRemainPrivateAndValid(t *testing.T) {
	raw := map[string]any{
		"interactor": map[string]any{"text": "active source"},
		"communication": map[string]any{"mode": "single_source", "interactors": map[string]any{
			"dual_source":   map[string]any{"text": "private dual"},
			"shared_source": map[string]any{"text": "private shared"},
			"single_source": map[string]any{"text": "active source"},
		}, "main": map[string]any{"prepend": map[string]any{"text": "private wrap"}}},
	}
	config, err := ParseJudgeConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err = ValidateJudgeConfig("communication", config); err != nil {
		t.Fatal(err)
	}
	if config.Communication.Harness != nil {
		t.Fatal("single run unexpectedly requires a harness")
	}
	projected, _ := json.Marshal(ProjectSubmissionConfig(raw))
	if strings.Contains(string(projected), "private") || strings.Contains(string(projected), "interactors") {
		t.Fatalf("private mode source leaked: %s", projected)
	}
	config.Communication.Interactors["unknown"] = JudgeAsset{Text: new("source")}
	if err = ValidateJudgeConfig("communication", config); err == nil {
		t.Fatal("unknown mode accepted")
	}
	delete(config.Communication.Interactors, "unknown")
	config.Communication.Interactors["dual_source"] = JudgeAsset{}
	if err = ValidateJudgeConfig("communication", config); err == nil {
		t.Fatal("empty inactive interactor accepted")
	}
}
