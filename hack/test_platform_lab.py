import importlib.util
import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock


spec = importlib.util.spec_from_file_location("platform_lab", Path(__file__).with_name("platform-lab.py"))
lab = importlib.util.module_from_spec(spec)
spec.loader.exec_module(lab)


class FixtureTests(unittest.TestCase):
    def test_tutorial_modules_share_reviewed_source_but_have_independent_configuration(self):
        config = {"execution": {"modules": {"redis": {"directory": "/reviewed/redis",
                   "inputs": {"node_size": "cache.local.small"}, "engines": ["terraform", "tofu"]}}}}
        lab.publish_workspace(config)
        lab.expand_catalog(config)
        modules = config["execution"]["modules"]
        self.assertEqual(len(modules), 6)
        for name in lab.SAMPLE_MODULES:
            self.assertEqual(modules[name]["name"], name)
            self.assertEqual(modules[name]["directory"], modules["redis"]["directory"])
            self.assertIn("sharing the approved Redis implementation", modules[name]["documentation"])
        modules["session-cache"]["inputs"]["node_size"] = "cache.local.medium"
        self.assertEqual(modules["redis"]["inputs"]["node_size"], "cache.local.small")
        self.assertEqual(modules["catalog-cache"]["inputs"]["node_size"], "cache.local.small")
        with self.assertRaises(RuntimeError):
            lab.expand_catalog(config)

    def test_catalog_expansion_preserves_worker_configuration_and_global_policy(self):
        with tempfile.TemporaryDirectory() as directory:
            config = {"development": True, "execution": {"image": "pinned-image",
                      "modules": {"redis": {"directory": "/reviewed/redis", "inputs": {}}}},
                      "policy": {"AllowedModules": ["redis"], "AllowDeletes": False},
                      "access": {"Bindings": [{"Role": "admin", "Teams": ["*"]}]}}
            path = Path(directory) / "config.json"
            path.write_text(json.dumps(config))
            replaced = []

            def kube(args, *, body=None, capture=False):
                if args[0] == "replace":
                    replaced.append(body)
                    return
                if args[1] == "namespace":
                    data = {"metadata": {"labels": {"infrakube.io/lab": lab.OWNER}}}
                elif args[1] == "jobs":
                    data = {"items": []}
                else:
                    worker = {"execution": {"modules": {"redis": {"directory": "/catalog"}},
                              "workerDatabaseRoles": {"existing": "keep-this-role"}}, "policy": config["policy"]}
                    if args[4] == lab.NAMESPACES[1]:
                        resumed = json.loads(json.dumps(config))
                        lab.publish_workspace(resumed)
                        lab.expand_catalog(resumed)
                        for name in lab.SAMPLE_MODULES:
                            entry = {key: value for key, value in resumed["execution"]["modules"][name].items()
                                     if key not in ("source", "documentation", "publicSourceFiles")}
                            entry["directory"] = "/catalog"
                            worker["execution"]["modules"][name] = entry
                    data = {"metadata": {"namespace": args[4], "resourceVersion": "123"},
                            "data": {"config.json": json.dumps(worker), "unrelated": "preserve"}}
                return SimpleNamespace(stdout=json.dumps(data).encode())

            with mock.patch.multiple(lab, LOCAL=Path(directory), ARGS=SimpleNamespace(context="lab"),
                                     kube=mock.Mock(side_effect=kube), create=True), mock.patch("builtins.print"):
                lab.expand_lab()
                calls = lab.kube.call_count
                lab.expand_lab()
                self.assertEqual(lab.kube.call_count, calls, "Repeat must not update cluster resources")
            updated = json.loads(path.read_text())
            self.assertEqual(updated["policy"], config["policy"])
            self.assertEqual(updated["access"], config["access"])
            self.assertEqual(path.stat().st_mode & 0o777, 0o600)
            self.assertEqual(len(replaced), 2)
            for document in replaced:
                self.assertEqual(document["metadata"]["resourceVersion"], "123")
                self.assertEqual(document["data"]["unrelated"], "preserve")
                worker = json.loads(document["data"]["config.json"])
                self.assertEqual(worker["execution"]["workerDatabaseRoles"], {"existing": "keep-this-role"})
                self.assertEqual(worker["policy"], config["policy"])
                for name in lab.SAMPLE_MODULES:
                    self.assertEqual(worker["execution"]["modules"][name]["directory"], "/catalog")
                    self.assertNotIn("publicSourceFiles", worker["execution"]["modules"][name])

    def test_catalog_expansion_refuses_unsafe_targets_before_writing(self):
        for unsafe in ("production", "unowned", "active-worker", "partial-catalog"):
            with self.subTest(unsafe=unsafe), tempfile.TemporaryDirectory() as directory:
                config = {"development": unsafe != "production", "execution": {
                    "modules": {"redis": {"directory": "/approved"}}}}
                if unsafe == "partial-catalog":
                    config["execution"]["modules"]["session-cache"] = {"directory": "/do-not-overwrite"}
                path = Path(directory) / "config.json"
                original = json.dumps(config)
                path.write_text(original)

                def kube(args, **kwargs):
                    if args[1] == "namespace":
                        data = {"metadata": {"labels": {"infrakube.io/lab": "other" if unsafe == "unowned" else lab.OWNER}}}
                    else:
                        data = {"items": [{"status": {"active": 1}}]}
                    return SimpleNamespace(stdout=json.dumps(data).encode())

                with mock.patch.multiple(lab, LOCAL=Path(directory), kube=mock.Mock(side_effect=kube)):
                    with self.assertRaises(RuntimeError):
                        lab.expand_lab()
                    self.assertFalse(any(call.args[0][0] == "replace" for call in lab.kube.call_args_list))
                self.assertEqual(path.read_text(), original)

    def test_workspace_refresh_pins_worker_image_without_cluster_updates(self):
        image = "registry:5000/infrakube-lab/platform@sha256:" + "a" * 64
        for candidate in [image, "mutable:tag"]:
            with self.subTest(candidate=candidate), tempfile.TemporaryDirectory() as directory:
                path = Path(directory) / "config.json"
                config = {"development": True, "execution": {"image": "old-image", "timeoutSeconds": 300,
                          "modules": {"redis": {"directory": "/approved"}}},
                          "access": {"Bindings": [{"Role": "admin", "Teams": ["*"]}]}}
                original = json.dumps(config)
                path.write_text(original)
                with mock.patch.multiple(lab, LOCAL=Path(directory), ARGS=SimpleNamespace(image=candidate),
                                         kube=mock.Mock(), create=True), mock.patch("builtins.print"):
                    if candidate == image:
                        lab.refresh_workspace()
                        updated = json.loads(path.read_text())
                        self.assertEqual(updated["execution"]["image"], image)
                        self.assertEqual(updated["execution"]["timeoutSeconds"], 300)
                        self.assertEqual(updated["access"], config["access"])
                        self.assertEqual(path.stat().st_mode & 0o777, 0o600)
                    else:
                        with self.assertRaises(RuntimeError):
                            lab.refresh_workspace()
                        self.assertEqual(path.read_text(), original)
                    lab.kube.assert_not_called()

    def test_workspace_refresh_rejects_non_development_configuration(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "config.json"
            original = json.dumps({"development": False})
            path.write_text(original)
            with mock.patch.object(lab, "LOCAL", Path(directory)):
                with self.assertRaises(RuntimeError):
                    lab.refresh_workspace()
            self.assertEqual(path.read_text(), original)

    def test_workspace_publication_preserves_execution_and_identity(self):
        config = {"execution": {"image": "pinned-image", "modules": {"redis": {"directory": "/approved"}},
                                "timeoutSeconds": 300},
                  "access": {"Bindings": [{"Role": "admin", "Teams": ["catalog"]}]}}
        config["execution"]["modules"]["session-cache"] = {
            "directory": "/approved", "documentation": "Start with Documentation > Tutorials > Lab walkthrough."}
        lab.publish_workspace(config)
        self.assertEqual(config["execution"]["image"], "pinned-image")
        self.assertEqual(config["execution"]["timeoutSeconds"], 300)
        self.assertEqual(config["access"]["Bindings"][0]["Teams"], ["catalog"])
        self.assertEqual(config["execution"]["modules"]["redis"]["publicSourceFiles"], ["main.tf"])
        self.assertEqual(config["workspace"]["clients"]["binary"], "infractl")
        self.assertIn("not a promise", config["stackSources"]["search-cache"]["locations"][0]["description"])
        self.assertIn("application catalog-cache", config["stackSources"]["catalog-cache"]["actions"][1]["command"])
        self.assertIn("Lab exercise: resize Search", [step["title"] for step in config["workspace"]["workflow"]])
        self.assertEqual(config["execution"]["modules"]["session-cache"]["directory"], "/approved")
        self.assertEqual(config["execution"]["modules"]["session-cache"]["documentation"], lab.SAMPLE_MODULE_GUIDE)

    def test_published_context_is_independent_of_host_home_and_checkout(self):
        published = []
        for root, home in [("/Users/example/project", "/Users/example"), ("/home/other/project", "/home/other")]:
            config = {"execution": {"modules": {"redis": {"directory": root + "/private-module"}}}}
            with mock.patch.object(lab, "ROOT", Path(root)), mock.patch.object(lab, "LOCAL", Path(root) / ".local/platform"), mock.patch.object(Path, "home", return_value=Path(home)):
                lab.publish_workspace(config)
            public = {"workspace": config["workspace"], "stackSources": config["stackSources"],
                      "moduleSource": config["execution"]["modules"]["redis"]["source"]}
            text = json.dumps(public)
            self.assertNotIn(root, text)
            self.assertNotIn(home, text)
            self.assertNotIn("Meaning of ~/", text)
            self.assertIn("examples/platform/search-cache.yaml", text)
            self.assertIn("not Git-backed", text)
            published.append(public)
        self.assertEqual(published[0], published[1])

    def test_multiple_kubectl_documents_pin_only_the_deployment(self):
        deployment = {"apiVersion": "apps/v1", "kind": "Deployment",
                      "spec": {"template": {"spec": {"containers": [{"name": "fixture", "image": "old:tag"}],
                                                     "nodeSelector": {"old": "node"}}}}}
        service = {"apiVersion": "v1", "kind": "Service", "spec": {"ports": [{"port": 8080}]}}
        stream = (json.dumps(deployment) + "\n" + json.dumps(service) + "\n").encode()
        config = {"execution": {"image": "registry.local/platform@sha256:" + "a" * 64,
                                "nodeSelector": {"kubernetes.io/hostname": "selected-node"}}}
        with tempfile.TemporaryDirectory() as directory:
            charts = Path(directory) / "charts"
            charts.mkdir()
            (charts / "index.yaml").write_text("entries: {}\n")
            (charts / "demo-0.1.0.tgz").write_bytes(b"packaged-chart")
            with mock.patch.multiple(lab, LOCAL=Path(directory), command=mock.Mock(),
                                     kube=mock.Mock(return_value=mock.Mock(stdout=stream)),
                                     apply=mock.Mock()):
                lab.fixture(config)
                applied = [call.args[0] for call in lab.apply.call_args_list]
                self.assertIn("demo-0.1.0.tgz", applied[0]["binaryData"])
                pod = applied[1]["spec"]["template"]["spec"]
                self.assertEqual(pod["containers"][0]["image"], config["execution"]["image"])
                self.assertEqual(pod["nodeSelector"], config["execution"]["nodeSelector"])
                self.assertEqual(applied[2], service)
                self.assertEqual(lab.kube.call_args.args[0][:3], ["rollout", "status", "deployment/fixture"])


if __name__ == "__main__":
    unittest.main()
