package problem

import "testing"

func TestComparisonIsInferredFromCheckerSource(t *testing.T) {
	for _, kind := range []string{"", "default", "testlib"} {
		config, err := ParseJudgeConfig(map[string]any{"checker": map[string]any{"kind": kind, "source": map[string]any{"text": "int main(){}"}}})
		if err != nil || config.Checker.Kind != "testlib" || ValidateJudgeConfig("traditional", config) != nil {
			t.Fatalf("source did not select special comparison: %+v %v", config, err)
		}
	}
	config, err := ParseJudgeConfig(nil)
	if err != nil || config.Checker != nil || ValidateJudgeConfig("traditional", config) != nil {
		t.Fatal("ordinary comparison was not the default")
	}
	for _, kind := range []string{"token", "unknown"} {
		if _, err := ParseJudgeConfig(map[string]any{"checker": map[string]any{"kind": kind}}); err == nil {
			t.Fatalf("retired comparison %q accepted", kind)
		}
	}
}
