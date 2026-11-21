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

func TestCopyValuesPreserveJSONNullsAndUnknownTextEnum(t *testing.T) {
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
	if got := string(values[0].(json.RawMessage)); got != `"owner"` {
		t.Fatalf("scalar JSON encoding changed: %s", got)
	}
	if got := string(values[1].(json.RawMessage)); got != `123456789012345678901234567890.12345678901234567890` {
		t.Fatalf("high precision JSON number changed: %s", got)
	}
	if got := string(values[2].(json.RawMessage)); got != "null" {
		t.Fatalf("JSON null changed: %s", got)
	}
	if values[3] != nil {
		t.Fatalf("SQL NULL changed into JSON data: %#v", values[3])
	}
	if values[5] != "admin" {
		t.Fatalf("unknown text enum was not preserved as its raw string: %#v", values[5])
	}
	fields[5].Format = pgtype.BinaryFormatCode
	if _, err := scanCopyValues(fields[5:], func(uint32) bool { return false }, func(...any) error {
		t.Fatal("unknown binary type unexpectedly reached Scan")
		return nil
	}, func() [][]byte { return nil }); err == nil {
		t.Fatal("unknown binary type was accepted")
	}
}

func TestTransformJSONVisibility(t *testing.T) {
	post := transformJSON([]byte(`{"visibility":"domain"}`), "content.posts", true)
	if string(post.([]byte)) != `{"visibility":"team"}` {
		t.Fatalf("post visibility mapping: %s", post)
	}
	revision := transformJSON([]byte(`{"visibility":"public","body":"x"}`), "content.post_revisions", true)
	if string(revision.([]byte)) != `{"body":"x"}` {
		t.Fatalf("legacy post revision visibility retained: %s", revision)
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
