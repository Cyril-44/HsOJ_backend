package main

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

func TestTransformJSONPreservesScalarRolesAndRewritesDomainIDs(t *testing.T) {
	got := transformJSON("owner", "team.members", true)
	if string(got.([]byte)) != `"owner"` {
		t.Fatalf("scalar JSON value lost its encoding: %s", got)
	}
	root := transformJSON([]byte(`{"problem":{"domainId":"`+rootID+`"}}`), "problem.content_versions", true)
	var rootValue map[string]any
	if err := json.Unmarshal(root.([]byte), &rootValue); err != nil {
		t.Fatal(err)
	}
	problem := rootValue["problem"].(map[string]any)
	if _, ok := problem["domainId"]; ok {
		t.Fatalf("root domain ID was retained: %s", root)
	}
	team := transformJSON([]byte(`{"problem":{"domainId":"20000000-0000-4000-8000-000000000001"}}`), "problem.content_versions", true)
	var teamValue map[string]any
	if err := json.Unmarshal(team.([]byte), &teamValue); err != nil {
		t.Fatal(err)
	}
	gotProblem := teamValue["problem"].(map[string]any)
	if gotProblem["teamId"] != "20000000-0000-4000-8000-000000000001" {
		t.Fatalf("team domain ID not rewritten: %s", team)
	}
}

func TestCopyProjectionPreservesAuditJSONNullsAndParent(t *testing.T) {
	fields := []pgconn.FieldDescription{
		{Name: "before_data", DataTypeOID: pgtype.JSONOID},
		{Name: "after_data", DataTypeOID: pgtype.JSONBOID},
		{Name: "detail", DataTypeOID: pgtype.JSONBOID},
		{Name: "sql_null", DataTypeOID: pgtype.JSONOID},
		{Name: "parent_id", DataTypeOID: pgtype.TextOID},
		{Name: "role", DataTypeOID: 16438, Format: pgtype.TextFormatCode},
	}
	wireValues := [][]byte{
		[]byte(`"owner"`),
		[]byte(`123456789012345678901234567890.12345678901234567890`),
		[]byte(`null`), nil, []byte(rootID), []byte("admin"),
	}
	pgTypes := pgtype.NewMap()
	values, err := scanCopyValues(fields, func(oid uint32) bool { return oid != 16438 }, func(destinations ...any) error {
		for i := range fields {
			if destinations[i] == nil {
				continue
			}
			if err := pgTypes.Scan(fields[i].DataTypeOID, pgtype.TextFormatCode, wireValues[i], destinations[i]); err != nil {
				return err
			}
		}
		return nil
	}, func() [][]byte { return wireValues })
	if err != nil {
		t.Fatal(err)
	}
	columns := []string{"before_data", "after_data", "detail", "sql_null", "parent_id", "role"}
	indexes := map[string]int{"before_data": 0, "after_data": 1, "detail": 2, "sql_null": 3, "parent_id": 4, "role": 5}
	record := projectCopyRecord("audit.row_history", columns, indexes, values, nil)
	if got := string(record["before_data"].(json.RawMessage)); got != `"owner"` {
		t.Fatalf("scalar JSON encoding changed: %s", got)
	}
	if got := string(record["after_data"].(json.RawMessage)); got != `123456789012345678901234567890.12345678901234567890` {
		t.Fatalf("high precision JSON number changed: %s", got)
	}
	if got := string(record["detail"].(json.RawMessage)); got != "null" {
		t.Fatalf("JSON null changed: %s", got)
	}
	if record["sql_null"] != nil {
		t.Fatalf("SQL NULL changed into JSON data: %#v", record["sql_null"])
	}
	if record["parent_id"] != rootID {
		t.Fatalf("audit parent evidence was rewritten: %v", record["parent_id"])
	}
	if record["role"] != "admin" {
		t.Fatalf("unknown text enum was not preserved as its raw string: %#v", record["role"])
	}
	fields[5].Format = pgtype.BinaryFormatCode
	if _, err := scanCopyValues(fields[5:], func(uint32) bool { return false }, func(...any) error {
		t.Fatal("unknown binary type unexpectedly reached Scan")
		return nil
	}, func() [][]byte { return nil }); err == nil {
		t.Fatal("unknown binary type was accepted")
	}
}

func TestTransformJSONVisibilityAndLegacyOperations(t *testing.T) {
	post := transformJSON([]byte(`{"visibility":"domain"}`), "content.posts", true)
	if string(post.([]byte)) != `{"visibility":"team"}` {
		t.Fatalf("post visibility mapping: %s", post)
	}
	revision := transformJSON([]byte(`{"visibility":"public","body":"x"}`), "content.post_revisions", true)
	if string(revision.([]byte)) != `{"body":"x"}` {
		t.Fatalf("legacy post revision visibility retained: %s", revision)
	}
	want := [][2]string{{"auth", "register_success"}, {"auth", "login_failure"}, {"user", "email_change"}, {"user", "password_change"}, {"admin", "login_settings_update"}}
	for i, input := range want {
		op, _ := legacyOperation(input[0], input[1])
		if op == "legacy_event" {
			t.Fatalf("known event %v did not map", input)
		}
		_ = i
	}
	if op, kind := legacyOperation("other", "unknown"); op != "legacy_event" || kind != "历史记录" {
		t.Fatalf("fallback = %q, %q", op, kind)
	}
}

func TestHomepageProjectionDropsRootTeamIdentity(t *testing.T) {
	got := homepageJSON([]byte(`{"id":"` + rootID + `","kind":"global","slug":"root","description":"hello","countdowns":[]}`))
	var data map[string]any
	if err := json.Unmarshal(got, &data); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(data, map[string]any{"description": "hello", "countdowns": []any{}}) {
		t.Fatalf("homepage projection = %#v", data)
	}
}
