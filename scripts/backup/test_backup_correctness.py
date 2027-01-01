"""Local fixtures only. No service control, live database or object store."""
import importlib.util
from pathlib import Path
import unittest
from unittest.mock import Mock, patch
from tempfile import TemporaryDirectory


def script(name):
    spec = importlib.util.spec_from_file_location(name, Path(__file__).with_name(name + ".py"))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


class RecoveryTest(unittest.TestCase):
    def test_consistency_boundary(self):
        restore = script("hsoj-pg-restore")
        first = dict(id="first", created_at="2026-01-01T01:00Z", completed_at="2026-01-01T01:10Z")
        second = dict(id="second", created_at="2026-01-01T02:00Z", completed_at="2026-01-01T02:10:00.500Z")
        unknown = dict(id="unknown", created_at="2026-01-01T02:05Z")
        index = dict(generations=[first, second, unknown])

        def choose(target, generation=""):
            return restore.select_generation_and_wals(index, generation_id=generation, target=target)

        before = "2026-01-01T02:10:00.499Z"
        self.assertEqual(choose(before), (first, [], "2026-01-01 02:10:00.499000+00:00"))
        self.assertEqual(choose(second["completed_at"])[0], second)
        for target, generation in [(before, "second"), (before, "unknown"), (first["created_at"], "")]:
            with self.assertRaisesRegex(RuntimeError, "verified completion"):
                choose(target, generation)
        self.assertEqual(choose("latest", "unknown")[0], unknown)

    def test_failed_index_retried_without_uploading_packs_again(self):
        backup = script("hsoj-minio-backup")
        clients = [Mock(base_path=name) for name in ("/a", "/b")]
        for client in clients:
            client.remote.side_effect = lambda *parts: "/".join(parts)
            client.list_dir.return_value = []
        published = []

        def put_json(_, path):
            if path.endswith("/index.json"):
                published.append(path)
                if len(published) == 1:
                    raise ConnectionError("simulated index failure")

        clients[1].put_json.side_effect = put_json
        s3 = Mock()
        s3.get_object.return_value = {"Body": Mock(iter_chunks=lambda **kw: [b"abc"])}
        live = {"file": dict(key="file", etag="abcd", size=3, last_modified="now")}
        config = dict(bucket="fixture", endpoint_url="fixture", access_key="fixture", secret_key="fixture")
        with TemporaryDirectory() as tmp, patch.object(backup.AlistClient, "from_env_all", return_value=clients), \
                patch.object(backup, "load_minio_config", return_value=config), \
                patch.object(backup, "create_s3_client", return_value=s3), \
                patch.object(backup, "list_live_objects", return_value=live), \
                patch("sys.argv", ["backup", "--manifest-db", tmp+"/manifest.db", "--lock-file", tmp+"/backup.lock",
                                   "--env-file", tmp+"/empty.env"]):
            Path(tmp, "empty.env").touch()
            self.assertEqual(backup.main(), 1)
            clients[0].reset_mock()
            self.assertEqual(backup.main(), 0)
            self.assertEqual(len(published), 2)
            clients[0].put_file.assert_not_called()
            self.assertEqual(backup.main(), 0)
            self.assertEqual(len(published), 2)
            s3.get_object.assert_called_once()
