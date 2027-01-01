import unittest
from unittest.mock import patch

import import_topcoder as tc


class TopCoderImporterTests(unittest.TestCase):
    def test_editor_contract_reloads_section_versions_before_publish(self):
        client = tc.HsOJClient("http://fixture.invalid", "")
        versions = dict(statement=1, config=2, testdata=3, acl=4)
        updated = dict(versions, testdata=4)
        with patch.object(client, "request", side_effect=[
            {"data": {"sectionVersions": versions}}, {"data": {}},
            {"data": {"sectionVersions": updated}}, {"data": {}},
        ]) as request:
            tc.write_testdata(client, "tc1", {"statement_id": "1"}, [], "int")
            tc.editor_publish(client, "tc1", "publish", "import")
        for index, expected in [(1, versions), (3, updated)]:
            payload = request.call_args_list[index].args[2]
            self.assertEqual(payload["expectedRevisions"], expected)
            self.assertNotIn("expectedRevision", payload)

    def test_index_requires_complete_archive_range(self):
        with self.assertRaisesRegex(RuntimeError, "incomplete"):
            tc.parse_bgcoder_index('print.php?id=1 print.php?id=3')
        data = " ".join(f"print.php?id={i}" for i in range(1, tc.BGCODER_LAST_ID + 1))
        entries = tc.parse_bgcoder_index(data)
        self.assertEqual(len(entries), tc.BGCODER_LAST_ID)
        self.assertEqual(entries[0]["bg_id"], 1)
        self.assertEqual(entries[-1]["bg_id"], tc.BGCODER_LAST_ID)

    @patch.object(tc, "fetch_system_tests")
    def test_testdata_preserves_examples_and_every_system_case(self, fetch):
        example = {"input": ["1"], "expected": "1", "explanation": ""}
        additional = {"input": ["2"], "expected": "2", "explanation": ""}
        fetch.return_value = [example, additional]
        entry = {"statement_id": "10"}
        result = tc.testdata_cases(entry, {"examples": [example]})
        self.assertEqual(result, [example, example, additional])
        self.assertEqual(entry["_system_test_count"], 2)

    def test_file_backed_testdata_uses_uuid_assets(self):
        cases = [{"input": ["4"], "expected": "16"}]
        payload = tc.testdata_payload(cases, "int", [("input-uuid", "output-uuid")])
        case = payload["groups"][0]["cases"][0]
        self.assertEqual(case["input"], {"fileId": "input-uuid"})
        self.assertEqual(case["expectedOutput"], {"fileId": "output-uuid"})
        self.assertTrue(tc.requires_file_assets([{"input": [], "expected": ""}], "String"))

    def test_freeform_examples_require_explicit_input_and_output(self):
        explicit = tc.parse_old_plain_examples("Example :\nInput : 4 26 1999\nOutput : Monday")
        self.assertEqual(explicit, [{"input": ["4 26 1999"], "expected": "Monday", "explanation": ""}])
        unsafe_math = tc.parse_old_plain_examples("Example:\n12*2=24\n24*4=96\nAnd return 96")
        self.assertEqual(unsafe_math, [])
        examples = tc.sample_sections([{"input": ["1"], "expected": "1", "explanation": ""}], "int")
        self.assertEqual(examples[0]["title"], "Example #1")

    def test_new_problem_receives_sitewide_view_grant(self):
        entry = {"statement_id": "10", "categories": [], "name": "Example",
                 "round": "SRM 1", "div1_level": "", "div2_level": ""}
        parsed = {"definition": {}, "examples": [], "statement": "Statement",
                  "notes": [], "constraints": []}
        payload = tc.create_payload(entry, "bank-id", "tc10", parsed, [], "int")
        self.assertEqual(payload["grants"], [{
            "subjectKind": "sitewide",
            "permission": "view", "effect": "allow",
            "reason": "TopCoder problems are visible site-wide",
        }])

    def test_statement_only_payload_disables_judging_and_keeps_source_text(self):
        entry = {"statement_id": "10", "categories": [], "name": "Example",
                 "round": "", "div1_level": "", "div2_level": "",
                 "_grader_enabled": False,
                 "grader_disabled_reason": "signature unavailable"}
        parsed = {"definition": {}, "examples": [], "statement": "Readable source text",
                  "notes": [], "constraints": []}
        payload = tc.create_payload(entry, "bank-id", "tc10", parsed, [], None)
        self.assertEqual(payload["languages"], [])
        self.assertEqual(payload["typeConfig"], {})
        sections = payload["branches"][0]["sections"]
        self.assertFalse(any(section["title"] == "Judge I/O" for section in sections))
        self.assertIn("Readable source text", sections[1]["markdown"])


if __name__ == "__main__":
    unittest.main()
