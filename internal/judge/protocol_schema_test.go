package judge

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

// Catch drift between the checked-in contract and the types the API sends or reads.
func TestJudgeStreamSchema(t *testing.T) {
	data, err := os.ReadFile("../../api/judge-protocol.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	type property struct {
		Const     string `json:"const"`
		Ref       string `json:"$ref"`
		MaxLength int    `json:"maxLength"`
	}
	type object struct {
		Properties map[string]property `json:"properties"`
		Required   []string            `json:"required"`
	}
	var schema struct {
		OneOf       []object          `json:"oneOf"`
		Definitions map[string]object `json:"definitions"`
	}
	if err := json.Unmarshal(data, &schema); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		MessageTypeJob: "job", MessageTypeJobProgress: "job_progress", MessageTypeJobResult: "job_result",
	}
	for _, envelope := range schema.OneOf {
		kind := envelope.Properties["message_type"].Const
		if len(envelope.Properties) != 2 || len(envelope.Required) != 2 {
			t.Errorf("unexpected envelope fields for %q", kind)
		}
		if name, ok := want[kind]; ok {
			if envelope.Properties["payload"].Ref != "#/definitions/"+name {
				t.Errorf("incorrect payload for %s", kind)
			}
			delete(want, kind)
		}
	}
	if len(want) != 0 {
		t.Errorf("missing envelope definitions: %v", want)
	}

	for name, value := range map[string]any{
		"job": Job{}, "job_progress": JobProgress{}, "case_progress": CaseProgress{},
		"job_result": JobResult{}, "case_result": CaseResult{},
		"case_artifact_preview": CaseArtifactPreview{}, "artifact_ref": ArtifactRef{},
	} {
		props := schema.Definitions[name].Properties
		typ := reflect.TypeOf(value)
		count := 0
		for i := 0; i < typ.NumField(); i++ {
			field := typ.Field(i)
			key, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if key == "-" {
				continue
			}
			count++
			prop, exists := props[key]
			if !exists {
				t.Errorf("%s.%s is missing from the schema", name, key)
			}
			if field.Type == reflect.TypeFor[*CaseArtifactPreview]() && prop.Ref != "#/definitions/case_artifact_preview" {
				t.Errorf("wrong preview type for %s.%s", name, key)
			}
		}
		if len(props) != count {
			t.Errorf("%s has %d fields in the schema, expected %d", name, len(props), count)
		}
	}
	if schema.Definitions["case_artifact_preview"].Properties["preview"].MaxLength != artifactPreviewLimit {
		t.Error("preview limit has drifted")
	}
}
