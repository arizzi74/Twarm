#!/usr/bin/env python3
"""Test focused release authorization in isolated Git repositories."""

import hashlib
import importlib.util
import json
from pathlib import Path
import re
import subprocess
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[1]
SPEC = importlib.util.spec_from_file_location("installer_release", ROOT / "scripts/check-installer-release.py")
POLICY = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(POLICY)


class InstallerReleaseScopeTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory(prefix="mact-installer-scope-")
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.git("init", "-q")
        self.git("config", "user.name", "Installer fixture")
        self.git("config", "user.email", "installer@example.invalid")
        self.write("README.md", "Original installer guidance\n")
        self.write("internal/worker/worker.go", "unchanged runtime\n")
        self.commit("baseline")
        self.baseline, self.tag = "v1.2.3", "v1.2.4"
        self.git("tag", self.baseline)

    def git(self, *arguments):
        return subprocess.check_output(["git", *arguments], cwd=self.root, stderr=subprocess.DEVNULL).decode().strip()

    def write(self, name, text):
        path = self.root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text)

    def commit(self, message):
        self.git("add", ".")
        self.git("commit", "-qm", message)
        return self.git("rev-parse", "HEAD")

    def target(self, changes=None):
        for name in changes or ("README.md",):
            self.write(name, "Updated installer guidance\n")
        self.sha = self.commit("installer update")
        self.git("tag", self.tag)

    def validate(self, **arguments):
        return POLICY.validate(**{"tag": self.tag, "baseline": self.baseline, "commit": self.sha,
                                  "latest": self.baseline, "root": self.root, **arguments})

    def test_all_explicit_installer_files_and_target_release_notes_are_allowed(self):
        changed = POLICY.ALLOWED | {f"docs/releases/{self.tag}.md"}
        self.target(changed)
        self.assertEqual(self.validate(), changed)

    def test_claude_compaction_scope_is_explicit_and_does_not_allow_audio_or_other_runtime_changes(self):
        changed = POLICY.COMPACTION_ALLOWED | {f"docs/releases/{self.tag}.md"}
        self.target(changed)
        self.assertEqual(self.validate(scope="claude-compaction"), changed)
        for name in ("internal/audio/audio.go", "native/whisper/source.env", "go.mod",
                     "scripts/publish-release.py", "internal/worker/worker.go", "README.md"):
            with self.subTest(path=name):
                self.setUp()
                self.target(("internal/claudeadapter/compaction.go", name))
                with self.assertRaises(POLICY.ScopeError):
                    self.validate(scope="claude-compaction")

    def test_claude_compaction_scope_cannot_bypass_tag_and_baseline_checks(self):
        self.target(("internal/claudeadapter/compaction.go",))
        for arguments in ({"latest": "v1.2.2"}, {"commit": "a" * 40}, {"tag": self.baseline}, {"scope": "unknown"}):
            with self.subTest(arguments=arguments), self.assertRaises(POLICY.ScopeError):
                self.validate(**{"scope": "claude-compaction", **arguments})

    def test_twarm_cutover_scope_excludes_unchanged_app_and_audio_features(self):
        changed = POLICY.TWARM_CUTOVER_ALLOWED | {f"docs/releases/{self.tag}.md"}
        self.target(changed)
        self.assertEqual(self.validate(scope="twarm-cutover"), changed)
        for name in ("go.mod", "internal/admin/static/webui.js", "internal/admin/admin.go", "internal/audio/audio.go", "internal/claudeadapter/runtime.go", "internal/releaseauth/verify.go"):
            self.setUp()
            self.target(("scripts/install.sh", name))
            with self.assertRaises(POLICY.ScopeError):
                self.validate(scope="twarm-cutover")

    def test_twarm_scope_requires_exact_reviewed_files_and_immutable_release_boundary(self):
        changed = POLICY.TWARM_MIGRATION_ALLOWED | {f"docs/releases/{self.tag}.md"}
        self.target(changed)
        self.assertEqual(self.validate(scope="twarm-migration"), changed)
        for arguments in ({"latest": "v1.2.2"}, {"commit": "a" * 40}, {"tag": self.baseline}):
            with self.assertRaises(POLICY.ScopeError):
                self.validate(scope="twarm-migration", **arguments)
        for name in ("go.mod", "package-lock.json", "internal/audio/audio.go", "internal/voice/encode.go",
                     "internal/worker/worker.go", "scripts/publish-release.py", ".github/workflows/security.yml"):
            self.setUp()
            self.target(("internal/releasemanager/repository.go", name))
            with self.assertRaises(POLICY.ScopeError):
                self.validate(scope="twarm-migration")

    def test_archive_scope_accepts_only_archive_implementation_and_release_controls(self):
        changed = POLICY.ARCHIVE_COMPATIBILITY_ALLOWED | {f"docs/releases/{self.tag}.md"}
        self.target(changed)
        self.assertEqual(self.validate(scope="archive-compatibility"), changed)
        for name in ("go.mod", "package-lock.json", "internal/audio/audio.go",
                     "internal/claudeadapter/runtime.go", "scripts/publish-release.py",
                     ".github/workflows/security.yml", "native/whisper/source.env"):
            with self.subTest(path=name):
                self.setUp()
                self.target(("internal/sessionarchive/preflight.go", name))
                with self.assertRaises(POLICY.ScopeError):
                    self.validate(scope="archive-compatibility")

    def test_archive_scope_cannot_bypass_immutable_tag_or_latest_baseline(self):
        self.target(("internal/sessionarchive/preflight.go",))
        for arguments in ({"latest": "v1.2.2"}, {"commit": "a" * 40}, {"tag": self.baseline}):
            with self.subTest(arguments=arguments), self.assertRaises(POLICY.ScopeError):
                self.validate(**{"scope": "archive-compatibility", **arguments})

    def test_usage_scope_allows_only_reviewed_account_polling_and_status_files(self):
        changed = POLICY.USAGE_ALLOWED | {f"docs/releases/{self.tag}.md"}
        self.target(changed)
        self.assertEqual(self.validate(scope="claude-usage"), changed)
        for name in ("internal/voice/voice.go", "native/piper/source.env", "go.mod", "scripts/publish-release.py", "internal/worker/worker.go"):
            with self.subTest(path=name):
                self.setUp()
                self.target(("internal/worker/claude_account_poll.go", name))
                with self.assertRaises(POLICY.ScopeError):
                    self.validate(scope="claude-usage")

    def test_skills_scope_refuses_unrelated_features_and_dependencies(self):
        changed = POLICY.SKILLS_ALLOWED | {f"docs/releases/{self.tag}.md"}
        self.target(changed)
        self.assertEqual(self.validate(scope="claude-skills"), changed)
        for name in ("internal/audio/audio.go", "go.mod", "scripts/publish-release.py", "native/whisper/source.env"):
            self.setUp()
            self.target(("internal/claudeadapter/skills.go", name))
            with self.assertRaises(POLICY.ScopeError):
                self.validate(scope="claude-skills")

    def test_runtime_dependencies_security_publisher_and_unrelated_docs_are_refused(self):
        for name in ("internal/worker/worker.go", "go.mod", "package-lock.json", "scripts/publish-release.py",
                     ".github/workflows/security.yml", "docs/operations.md", "docs/releases/v1.2.3.md"):
            with self.subTest(path=name):
                self.setUp()
                self.target(("README.md", name))
                with self.assertRaises(POLICY.ScopeError):
                    self.validate()

    def test_skills_ui_scope_cannot_skip_tests_for_backend_or_audio_changes(self):
        changed = POLICY.SKILLS_UI_ALLOWED | {f"docs/releases/{self.tag}.md"}
        self.target(changed)
        self.assertEqual(self.validate(scope="claude-skills-ui"), changed)
        for name in ("internal/claudeadapter/skills.go", "internal/worker/agent.go", "internal/audio/audio.go", "go.mod"):
            self.setUp()
            self.target(("internal/admin/static/webui.css", name))
            with self.assertRaises(POLICY.ScopeError):
                self.validate(scope="claude-skills-ui")

    def test_question_scope_refuses_unrelated_runtime_voice_or_dependency_changes(self):
        changed = POLICY.QUESTIONS_ALLOWED | {f"docs/releases/{self.tag}.md"}
        self.target(changed)
        self.assertEqual(self.validate(scope="webui-questions"), changed)
        for name in ("internal/audio/audio.go", "go.mod", "internal/worker/agent.go", "scripts/publish-release.py"):
            self.setUp()
            self.target(("internal/admin/static/webui.js", name))
            with self.assertRaises(POLICY.ScopeError):
                self.validate(scope="webui-questions")

    def test_webui_scope_refuses_backend_audio_and_dependency_changes(self):
        changed = POLICY.WEBUI_ALLOWED | {f"docs/releases/{self.tag}.md"}
        self.target(changed)
        self.assertEqual(self.validate(scope="webui"), changed)
        for name in ("internal/admin/webui.go", "internal/registry/events.go", "internal/worker/agent.go",
                     "internal/audio/audio.go", "go.mod", "package-lock.json", "scripts/publish-release.py"):
            self.setUp()
            self.target(("internal/admin/static/webui.css", name))
            with self.assertRaises(POLICY.ScopeError):
                self.validate(scope="webui")

    def test_worker_maintenance_scope_refuses_unrelated_changes(self):
        changed = POLICY.WORKER_MAINTENANCE_ALLOWED | {f"docs/releases/{self.tag}.md"}
        self.target(changed)
        self.assertEqual(self.validate(scope="worker-maintenance"), changed)
        for name in ("internal/audio/audio.go", "native/whisper/source.env", "go.mod", "package-lock.json", "scripts/publish-release.py", ".github/workflows/security.yml"):
            self.setUp()
            self.target(("internal/worker/restart.go", name))
            with self.assertRaises(POLICY.ScopeError):
                self.validate(scope="worker-maintenance")

    def test_idle_verification_scope_refuses_unrelated_changes(self):
        changed = POLICY.IDLE_VERIFICATION_ALLOWED | {f"docs/releases/{self.tag}.md"}
        self.target(changed)
        self.assertEqual(self.validate(scope="idle-verification"), changed)
        for name in ("internal/audio/audio.go", "go.mod", "package-lock.json", "internal/worker/agent.go", ".github/workflows/security.yml"):
            with self.subTest(path=name):
                self.setUp()
                self.target(("internal/worker/update.go", name))
                with self.assertRaises(POLICY.ScopeError):
                    self.validate(scope="idle-verification")

    def test_recent_history_scope_refuses_unrelated_changes(self):
        changed = POLICY.RECENT_HISTORY_ALLOWED | {f"docs/releases/{self.tag}.md"}
        self.target(changed)
        self.assertEqual(self.validate(scope="recent-history"), changed)
        for name in ("internal/audio/audio.go", "native/whisper/source.env", "go.mod", "package-lock.json", "scripts/publish-release.py", ".github/workflows/security.yml"):
            with self.subTest(path=name):
                self.setUp()
                self.target(("internal/worker/webui_recent_history.go", name))
                with self.assertRaises(POLICY.ScopeError):
                    self.validate(scope="recent-history")

    def test_recent_history_allows_only_the_reviewed_yaml_dependency_patch(self):
        manifest = {"devDependencies": {"js-yaml": "4.3.2", "mermaid": "12.2.0"}}
        lock = {"packages": {"": {"devDependencies": dict(manifest["devDependencies"])},
                            "node_modules/js-yaml": {"version": "4.3.2", "resolved": "old", "integrity": "old"}}}
        inventory = {"packages": [{"name": "js-yaml", "version": "4.3.2", "prebundled": False}]}
        secret_policy = {"current": []}
        documents = {"package.json": manifest, "package-lock.json": lock,
                     "internal/admin/static/webui-mermaid-dependencies.json": inventory,
                     "scripts/secrets-allowlist.json": secret_policy}
        for name, value in documents.items():
            self.write(name, json.dumps(value))
        for name in POLICY.RECENT_HISTORY_YAML_PATCH - documents.keys():
            self.write(name, "old generated bundle content")
        self.commit("published baseline with YAML parser")
        self.git("tag", "v1.2.5")
        self.baseline, self.tag = "v1.2.5", "v1.2.6"
        manifest["devDependencies"]["js-yaml"] = "4.3.3"
        lock["packages"][""]["devDependencies"]["js-yaml"] = "4.3.3"
        lock["packages"]["node_modules/js-yaml"].update(version="4.3.3",
            resolved="https://registry.npmjs.org/js-yaml/-/js-yaml-4.3.3.tgz", integrity=POLICY.YAML_PATCH_INTEGRITY)
        inventory["packages"][0]["version"] = "4.3.3"
        secret_policy["current"].append({
            "fingerprint": "files/internal/admin/static/webui-mermaid-runtime.js:generic-api-key:594",
            "sha256": hashlib.sha256(b"new generated bundle content").hexdigest(),
        })
        for name, value in documents.items():
            self.write(name, json.dumps(value))
        for name in POLICY.RECENT_HISTORY_YAML_PATCH - documents.keys():
            self.write(name, "new generated bundle content")
        self.sha = self.commit("security correction")
        self.git("tag", self.tag)
        self.assertEqual(self.validate(scope="recent-history"), POLICY.RECENT_HISTORY_YAML_PATCH)
        manifest["devDependencies"]["mermaid"] = "99.0.0"
        self.write("package.json", json.dumps(manifest))
        self.sha = self.commit("unrelated package change")
        self.tag = "v1.2.7"
        self.git("tag", self.tag)
        with self.assertRaises(POLICY.ScopeError):
            self.validate(scope="recent-history")

    def test_browser_persistence_scope_refuses_unrelated_changes(self):
        changed = POLICY.BROWSER_PERSISTENCE_ALLOWED | {f"docs/releases/{self.tag}.md"}
        self.target(changed)
        self.assertEqual(self.validate(scope="browser-persistence"), changed)
        for name in ("internal/audio/audio.go", "native/whisper/source.env", "go.mod", "package-lock.json", "scripts/publish-release.py", ".github/workflows/security.yml"):
            with self.subTest(path=name):
                self.setUp()
                self.target(("internal/interactive/persistence.go", name))
                with self.assertRaises(POLICY.ScopeError):
                    self.validate(scope="browser-persistence")

    def test_claude_mcp_scope_excludes_other_features(self):
        changed = POLICY.CLAUDE_MCP_ALLOWED | {f"docs/releases/{self.tag}.md"}
        self.target(changed)
        self.assertEqual(self.validate(scope="claude-mcp"), changed)
        for name in ("internal/audio/audio.go", "native/whisper/source.env", "internal/worker/restart.go", "internal/registry/worker_restart.go", "go.mod", "package-lock.json", "scripts/publish-release.py", ".github/workflows/security.yml"):
            self.setUp()
            self.target(("internal/claudeadapter/mcp.go", name))
            with self.assertRaises(POLICY.ScopeError):
                self.validate(scope="claude-mcp")

    def test_invalid_or_nonadvancing_stable_tags_are_refused(self):
        self.target()
        for tag in ("main", "v1.2.4-rc1", "v01.2.4", "v1.2.4\n", self.baseline, "v0.9.9"):
            with self.subTest(tag=tag), self.assertRaises(POLICY.ScopeError):
                self.validate(tag=tag)
        for baseline in ("main", "v1.2.3-rc1", "v01.2.3", "v1.2.3\n", ""):
            with self.subTest(baseline=baseline), self.assertRaises(POLICY.ScopeError):
                self.validate(baseline=baseline, latest=baseline)

    def test_baseline_must_exist_and_be_latest_published_release(self):
        self.target()
        with self.assertRaises(POLICY.ScopeError):
            self.validate(latest="v1.2.2")
        with self.assertRaises(subprocess.CalledProcessError):
            self.validate(baseline="v1.2.2", latest="v1.2.2")

    def test_nonancestor_baseline_is_refused(self):
        self.git("checkout", "--orphan", "unrelated")
        self.target()
        with self.assertRaises(subprocess.CalledProcessError):
            self.validate()

    def test_expected_commit_head_and_actual_target_tag_must_match(self):
        self.target()
        with self.assertRaises(POLICY.ScopeError):
            self.validate(commit="a" * 40)
        self.write("README.md", "Another installer change\n")
        new_head = self.commit("after tag")
        with self.assertRaises(POLICY.ScopeError):
            self.validate(commit=new_head)

    def test_annotated_tags_are_accepted_and_missing_target_or_empty_diff_refused(self):
        self.target()
        self.git("tag", "-a", "v1.2.5", "-m", "annotated installer release")
        self.validate(tag="v1.2.5")
        with self.assertRaises(subprocess.CalledProcessError):
            self.validate(tag="v1.2.6")
        self.git("tag", "v1.2.7", f"refs/tags/{self.baseline}")
        with self.assertRaises(POLICY.ScopeError):
            self.validate(tag="v1.2.7", commit=self.git("rev-parse", f"refs/tags/{self.baseline}"))

    def test_allowed_name_cannot_hide_symlink_or_rename_from_runtime_path(self):
        self.write("README.md", "New guidance\n")
        (self.root / "scripts").mkdir()
        (self.root / "scripts/install.sh").symlink_to("../internal/worker/worker.go")
        self.sha = self.commit("unsafe indirection")
        self.git("tag", self.tag)
        with self.assertRaises(POLICY.ScopeError):
            self.validate()
        self.setUp()
        self.git("mv", "internal/worker/worker.go", "README.runtime")
        self.sha = self.commit("runtime rename")
        self.git("tag", self.tag)
        with self.assertRaises(POLICY.ScopeError):
            self.validate()


class InstallerReleaseWorkflowTest(unittest.TestCase):
    def test_each_release_mode_requires_its_checks_before_signing(self):
        text = (ROOT / ".github/workflows/release.yml").read_text()
        section = text.split("  test-and-build:\n", 1)[1]
        expression = section.split("    if: >-\n", 1)[1].split("    runs-on:", 1)[0]
        checks = {"go-checks", "browser", "native-session-archive", "installer-tests",
                  "claude-compaction-tests", "claude-usage-tests", "claude-skills-tests",
                  "webui-question-tests", "webui-tests", "worker-maintenance-tests"}
        modes = {
            "full": (None, {"go-checks", "browser", "native-session-archive"}),
            "installer": ("installer_only", {"installer-tests"}),
            "compaction": ("claude_compaction_only", {"claude-compaction-tests"}),
            "usage": ("claude_usage_only", {"claude-usage-tests"}),
            "skills": ("claude_skills_only", {"claude-skills-tests"}),
            "questions": ("webui_questions_only", {"webui-question-tests"}),
            "webui": ("webui_only", {"webui-tests"}),
            "worker-maintenance": ("worker_maintenance_only", {"worker-maintenance-tests"}),
            "browser-persistence": (("worker_maintenance_only", "browser_persistence_only"), {"worker-maintenance-tests"}),
            "idle-verification": (("worker_maintenance_only", "idle_verification_only"), {"worker-maintenance-tests"}),
            "recent-history": (("worker_maintenance_only", "recent_history_only"), {"worker-maintenance-tests"}),
            "twarm-cutover": (("worker_maintenance_only", "twarm_migration_only", "twarm_cutover_only"), {"worker-maintenance-tests"}),
            "twarm-migration": (("worker_maintenance_only", "twarm_migration_only"), {"worker-maintenance-tests"}),
            "archive-compatibility": (("worker_maintenance_only", "archive_compatibility_only"), {"worker-maintenance-tests", "native-session-archive"}),
        }
        def permits(flags, results):
            rendered = re.sub(r"needs\.release-mode\.outputs\.([a-z_]+)",
                              lambda m: repr("true" if m[1] in flags else "false"), expression)
            rendered = re.sub(r"needs\.([a-z-]+)\.result", lambda m: repr(results[m[1]]), rendered)
            rendered = rendered.replace("always()", "True").replace("cancelled()", "False")
            rendered = rendered.replace("&&", " and ").replace("||", " or ")
            rendered = re.sub(r"!(?!=)", " not ", rendered)
            return eval(" ".join(rendered.split()), {"__builtins__": {}}, {})
        for mode, (flag, required) in modes.items():
            flags = set(flag) if isinstance(flag, tuple) else ({flag} if flag else set())
            results = {name: "success" if name in required else "skipped" for name in checks}
            results.update({"release-mode": "success", "package": "success", "security": "success"})
            with self.subTest(mode=mode):
                self.assertTrue(permits(flags, results))
            for job in required | {"release-mode", "package", "security"}:
                for outcome in ("failure", "skipped", "cancelled"):
                    with self.subTest(mode=mode, job=job, outcome=outcome):
                        self.assertFalse(permits(flags, {**results, job: outcome}))

    def test_manual_scope_proof_gates_both_focused_mode_and_normal_validation(self):
        text = (ROOT / ".github/workflows/release.yml").read_text()
        self.assertIn("github.event_name == 'workflow_dispatch' && inputs.installer_only", text)
        self.assertIn('test "$RELEASE_REF" = "refs/tags/$RELEASE_TAG"', text)
        proof = text.index("python3 scripts/check-installer-release.py --repo")
        self.assertLess(proof, text.index("printf 'installer_only=true"))
        sections = re.split(r"^  ([a-z][a-z-]+):\n", text.split("jobs:\n", 1)[1], flags=re.MULTILINE)
        jobs = dict(zip(sections[1::2], sections[2::2]))
        for name in ("go-checks", "native-session-archive", "browser"):
            self.assertIn("needs: release-mode", jobs[name])
            self.assertIn("if: needs.release-mode.outputs.installer_only != 'true'", jobs[name])
            self.assertIn("needs.release-mode.outputs.claude_compaction_only != 'true'", jobs[name])
        self.assertIn("if: needs.release-mode.outputs.installer_only == 'true'", jobs["installer-tests"])
        gate = jobs["test-and-build"]
        self.assertIn("always() && !cancelled()", gate)
        for name in ("release-mode", "package", "security", "installer-tests", "go-checks", "browser", "native-session-archive", "claude-compaction-tests", "claude-usage-tests"):
            self.assertIn(f"needs.{name}.result == 'success'", gate)
        for name in ("go-checks", "browser", "native-session-archive", "installer-tests", "claude-compaction-tests", "claude-usage-tests"):
            self.assertIn(f"needs.{name}.result == 'skipped'", gate)
        self.assertIn("needs.release-mode.outputs.installer_only == 'false'", gate)
        self.assertIn("needs.release-mode.outputs.installer_only == 'true'", gate)
        self.assertIn("verify-provenance", gate)
        self.assertIn("if: always() && !cancelled() && needs.test-and-build.result == 'success'", jobs["publish"])
        for name in ("native-whisper", "native-speech"):
            self.assertIn("needs: release-mode", jobs[name])
            self.assertIn("run-smoke-tests: ${{ needs.release-mode.outputs.installer_only != 'true' && needs.release-mode.outputs.claude_compaction_only != 'true' && needs.release-mode.outputs.claude_usage_only != 'true' && needs.release-mode.outputs.claude_skills_only != 'true' && needs.release-mode.outputs.webui_questions_only != 'true' && needs.release-mode.outputs.webui_only != 'true' && needs.release-mode.outputs.worker_maintenance_only != 'true' }}", jobs[name])
        self.assertIn("github.event_name == 'workflow_dispatch' && inputs.claude_compaction_only", text)
        self.assertIn('for mode in "$INSTALLER_ONLY" "$CLAUDE_COMPACTION_ONLY" "$CLAUDE_USAGE_ONLY"', text)
        self.assertIn('if (( selected > 1 )); then', text)
        self.assertLess(text.index("--scope claude-compaction"), text.index("installer_only=false\\nclaude_compaction_only=true"))
        focused = jobs["claude-compaction-tests"]
        self.assertIn("if: needs.release-mode.outputs.claude_compaction_only == 'true'", focused)
        self.assertIn("go test -race ./internal/claudeadapter -run 'TestClaude(Compaction|AutomaticCompaction)", focused)
        self.assertIn("go test -race ./internal/worker -run 'TestClaudeWorkerIntegration|TestWebUICompact", focused)
        self.assertNotIn("go test -race ./internal/claudeadapter ./internal/codexadapter", focused)
        self.assertIn("node scripts/test-claude-ui.cjs", focused)
        self.assertNotIn("npm run test:browser", focused)
        self.assertNotIn("test-admin-audio", focused)
        webui = jobs["webui-tests"]
        self.assertIn("if: needs.release-mode.outputs.webui_only == 'true'", webui)
        self.assertIn("--scope webui --repo", text)
        self.assertIn("node scripts/test-webui-ios-header.cjs", webui)
        self.assertIn("node scripts/test-webui.cjs", webui)
        self.assertNotIn("npm run test:browser", webui)
        self.assertNotIn("go test", webui)
        self.assertNotIn("test-admin-audio", webui)
        self.assertIn("needs.webui-tests.result == 'success'", gate)
        self.assertIn("needs.webui-tests.result == 'skipped'", gate)
        questions = jobs["webui-question-tests"]
        self.assertIn("if: needs.release-mode.outputs.webui_questions_only == 'true'", questions)
        self.assertIn("node scripts/test-webui-question-answers.cjs", questions)
        self.assertIn("node scripts/test-webui-async-questions.cjs", questions)
        self.assertNotIn("npm run test:browser", questions)
        self.assertNotIn("test-admin-audio", questions)
        self.assertIn("needs.webui-question-tests.result == 'success'", gate)
        self.assertIn("needs.webui-question-tests.result == 'skipped'", gate)
        skills = jobs["claude-skills-tests"]
        self.assertIn("scope=claude-skills", text)
        self.assertIn("then scope=claude-skills-ui", text)
        self.assertIn("UI-only modifier requires the scoped skills release mode", text)
        self.assertIn("if: needs.release-mode.outputs.claude_skills_ui_only != 'true'", skills)
        self.assertIn("node scripts/test-claude-ui.cjs --skills-only", skills)
        self.assertIn("TestClaudeWorkerIntegration|TestClaudeSkill", skills)
        self.assertNotIn("npm run test:browser", skills)
        self.assertNotIn("test-admin-audio", skills)
        self.assertIn("needs.claude-skills-tests.result == 'success'", gate)
        self.assertIn("needs.claude-skills-tests.result == 'skipped'", gate)
        usage = jobs["claude-usage-tests"]
        self.assertIn("if: needs.release-mode.outputs.claude_usage_only == 'true'", usage)
        self.assertIn("--scope claude-usage", text)
        self.assertIn("node scripts/test-claude-ui.cjs --usage-only", usage)
        self.assertIn("node scripts/test-claude-ui.cjs --cost-only", usage)
        self.assertIn("TestClaudeSessionCost", usage)
        self.assertIn("TestNativeUsage", usage)
        self.assertNotIn("npm run test:browser", usage)
        self.assertNotIn("test-admin-audio", usage)
        self.assertIn("needs.release-mode.outputs.claude_usage_only == 'false'", gate)
        self.assertIn("needs.release-mode.outputs.claude_usage_only == 'true'", gate)

    def test_twarm_modifier_checks_aliases_trust_and_branding_without_audio(self):
        text = (ROOT / ".github/workflows/release.yml").read_text()
        self.assertIn("\"$TWARM_MIGRATION_ONLY\" == 'true' && \"$WORKER_MAINTENANCE_ONLY\" != 'true'", text)
        self.assertIn("then scope=twarm-migration", text)
        self.assertIn("then scope=twarm-cutover", text)
        self.assertIn("The Twarm cutover modifier requires the guarded Twarm migration mode", text)
        self.assertIn("needs.release-mode.outputs.twarm_cutover_only != 'true'", text)
        self.assertIn("if (( modifiers > 1 )); then", text)
        job = text.split("  worker-maintenance-tests:\n", 1)[1].split("  package:\n", 1)[0]
        for required in ("./internal/releasemanager ./internal/releaseauth ./internal/distribution", "node scripts/build-brand-assets.mjs --check", "node scripts/test-site.cjs", "node scripts/test-password-auth.cjs", "node scripts/test-webui-notifications.cjs"):
            self.assertIn(required, job)
        self.assertNotIn("test-admin-audio", job)
        self.assertNotIn("npm run test:browser", job)

    def test_worker_maintenance_checks_are_scoped_and_do_not_run_audio(self):
        text = (ROOT / ".github/workflows/release.yml").read_text()
        job = text.split("  worker-maintenance-tests:\n", 1)[1].split("  package:\n", 1)[0]
        self.assertIn("inputs.worker_maintenance_only", text)
        self.assertIn("scope=worker-maintenance", text)
        self.assertIn('--scope "$scope"', text)
        for required in ("go test -race ./internal/claudeadapter", "./internal/workerrestart", "Test(TelegramWorkerRestart|WebUIWorkerRestart)", "node scripts/test-webui-worker-restart.cjs", "node scripts/test-webui.cjs"):
            self.assertIn(required, job)
        self.assertNotIn("test-admin-audio", job)
        self.assertNotIn("npm run test:browser", job)

    def test_claude_mcp_modifier_requires_scope_and_affected_checks(self):
        text = (ROOT / ".github/workflows/release.yml").read_text()
        self.assertIn('"$CLAUDE_MCP_ONLY" == \'true\' && "$WORKER_MAINTENANCE_ONLY" != \'true\'', text)
        self.assertIn('then scope=claude-mcp', text)
        job = text.split("  worker-maintenance-tests:\n", 1)[1].split("  package:\n", 1)[0]
        self.assertIn("if: needs.release-mode.outputs.claude_mcp_only == 'true'", job)
        self.assertIn("if: needs.release-mode.outputs.claude_mcp_only != 'true'", job)
        self.assertIn("node scripts/test-webui-claude-mcp.cjs", job)
        self.assertIn("go test -race ./internal/claudeadapter -count=1", job)
        self.assertIn("TestClaudeMCP|Test.*MCP|Test.*UpdateSafety", job)
        self.assertNotIn("test-admin-audio", job)

    def test_archive_modifier_requires_scope_native_proof_and_affected_checks(self):
        text = (ROOT / ".github/workflows/release.yml").read_text()
        self.assertIn('"$ARCHIVE_COMPATIBILITY_ONLY" == \'true\' && "$WORKER_MAINTENANCE_ONLY" != \'true\'', text)
        self.assertIn('"$ARCHIVE_COMPATIBILITY_ONLY" == \'true\' && "$CLAUDE_MCP_ONLY" == \'true\'', text)
        self.assertIn('then scope=archive-compatibility', text)
        native = text.split("  native-session-archive:\n", 1)[1].split("  native-whisper:\n", 1)[0]
        self.assertIn("needs.release-mode.outputs.archive_compatibility_only == 'true'", native)
        job = text.split("  worker-maintenance-tests:\n", 1)[1].split("  package:\n", 1)[0]
        self.assertIn("go test -race ./internal/sessionarchive -count=1", job)
        self.assertIn("TestArchive|TestRestore|TestSessionArchive|TestWebUISessionArchive|TestWebUIArchive|TestNativeSelfContained", job)
        self.assertIn("node scripts/test-webui-session-management.cjs", job)
        self.assertEqual(job.count("needs.release-mode.outputs.archive_compatibility_only != 'true'"), 3)
        self.assertNotIn("test-admin-audio", job)
        self.assertNotIn("npm run test:browser", job)

    def test_browser_modifier_requires_scope_and_only_browser_checks(self):
        text = (ROOT / ".github/workflows/release.yml").read_text()
        self.assertIn("then scope=browser-persistence", text)
        job = text.split("  worker-maintenance-tests:\n", 1)[1].split("  package:\n", 1)[0]
        self.assertEqual(job.count("needs.release-mode.outputs.browser_persistence_only != 'true'"), 3)
        self.assertEqual(job.count("needs.release-mode.outputs.browser_persistence_only == 'true'"), 2)
        self.assertIn("Test.*(Browser|WebUIRejectsClientContext)", job)
        self.assertIn("WEBUI_BROWSER=webkit node scripts/test-webui-browser.cjs", job)
        self.assertNotIn("npm run test:browser", job)
        launcher = (ROOT / ".github/workflows/installer-release-launch.yml").read_text()
        self.assertIn("'worker_maintenance_only': True, 'browser_persistence_only': True", launcher)
        self.assertIn("release/browser-v", launcher)

    def test_recent_history_modifier_requires_scope_and_only_history_checks(self):
        text = (ROOT / ".github/workflows/release.yml").read_text()
        self.assertIn("then scope=recent-history", text)
        job = text.split("  worker-maintenance-tests:\n", 1)[1].split("  package:\n", 1)[0]
        self.assertEqual(job.count("needs.release-mode.outputs.recent_history_only != 'true'"), 3)
        self.assertEqual(job.count("needs.release-mode.outputs.recent_history_only == 'true'"), 2)
        self.assertIn("Test.*(WebUIRecentHistory|WebUIHistory", job)
        self.assertIn("node scripts/test-webui-progressive-history.cjs", job)
        self.assertIn("node scripts/test-webui-tools.cjs", job)
        self.assertNotIn("npm run test:browser", job)
        launcher = (ROOT / ".github/workflows/installer-release-launch.yml").read_text()
        self.assertIn("'worker_maintenance_only': True, 'recent_history_only': True", launcher)
        self.assertIn("release/history-v", launcher)

    def test_idle_verification_modifier_runs_only_affected_checks(self):
        text = (ROOT / ".github/workflows/release.yml").read_text()
        self.assertIn("then scope=idle-verification", text)
        job = text.split("  worker-maintenance-tests:\n", 1)[1].split("  package:\n", 1)[0]
        self.assertEqual(job.count("needs.release-mode.outputs.idle_verification_only != 'true'"), 3)
        self.assertEqual(job.count("needs.release-mode.outputs.idle_verification_only == 'true'"), 2)
        self.assertIn("Test.*(Update|WorkerRestart)", job)
        self.assertIn("node scripts/test-webui-progressive-history.cjs", job)
        self.assertIn("node scripts/test-webui-auth.cjs", job)
        launcher = (ROOT / ".github/workflows/installer-release-launch.yml").read_text()
        self.assertIn("'worker_maintenance_only': True, 'idle_verification_only': True", launcher)
        self.assertIn("release/idle-v", launcher)

    def test_native_smoke_defaults_and_cache_admission_stay_strict(self):
        for name in ("native-whisper", "native-speech"):
            text = (ROOT / f".github/workflows/{name}.yml").read_text()
            self.assertEqual(len(re.findall(r"run-smoke-tests:\n(?:[^\n]*\n){1,3}        default: true", text)), 2)
            self.assertIn("inputs.run-smoke-tests && steps.native-cache.outputs.cache-hit != 'true'", text)
            # Source inventory audits remain unconditional; only inference steps opt out.
            self.assertNotRegex(text, r"Audit[^\n]*\n        if:")


if __name__ == "__main__":
    unittest.main()
