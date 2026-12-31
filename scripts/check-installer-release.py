#!/usr/bin/env python3
"""Authorize focused release checks only for an exact, narrow Git diff."""

import argparse
import hashlib
import json
from pathlib import Path
import re
import subprocess
import sys


ROOT = Path(__file__).resolve().parents[1]
STABLE = re.compile(r"v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)")
ALLOWED = frozenset({
    "README.md", "docs/admin.md", "docs/claude-code.md", "docs/installation.md",
    "docs/mact-migration.md", "docs/overview.md", "docs/security-boundaries.md",
    "docs/security-remediation.md", "internal/admin/static/index.html",
    "internal/admin/worker_enrollments.go", "internal/admin/worker_enrollments_test.go",
    "internal/distribution/bootstrap_test.go", "internal/releasemanager/setup_gateway_finish.go",
    "internal/releasemanager/setup_gateway_finish_test.go", "scripts/install.sh",
    "scripts/test-admin-ui.cjs", "scripts/test-site.cjs", "site/index.html",
    ".github/workflows/installer-release-launch.yml",
    ".github/workflows/installer-release-publish.yml",
    ".github/workflows/release.yml", ".github/workflows/native-whisper.yml",
    ".github/workflows/native-speech.yml", "scripts/check-installer-release.py",
    "scripts/test_ci_installer_release.py",
})

COMPACTION_ALLOWED = frozenset({
    "docs/claude-code.md", ".github/workflows/release.yml",
    "internal/claudeadapter/compaction.go", "internal/claudeadapter/compaction_test.go",
    "internal/claudeadapter/runtime.go", "internal/claudeadapter/runtime_test.go",
    "internal/claudeadapter/rpc.go", "internal/claudeadapter/process.go",
    "internal/claudeadapter/lifecycle.go", "internal/worker/slash_commands.go",
    "internal/worker/claude_integration_test.go", "internal/admin/static/webui.js",
    "internal/admin/static/webui-command-ui.js", "scripts/test-claude-ui.cjs",
    "scripts/check-installer-release.py", "scripts/test_ci_installer_release.py",
})

USAGE_ALLOWED = frozenset({
    ".github/workflows/release.yml", "docs/claude-code.md",
    "internal/claudeadapter/native_usage.go", "internal/claudeadapter/native_usage_test.go",
    "internal/claudeadapter/process.go", "internal/claudeadapter/runtime.go",
    "internal/claudeadapter/runtime_test.go", "internal/claudeadapter/status.go",
    "internal/claudeadapter/status_test.go", "internal/claudeadapter/session_cost.go",
    "internal/claudeadapter/session_cost_test.go", "internal/worker/claude_status_test.go",
    "internal/codexadapter/claude_status.go", "internal/admin/static/webui.js",
    "internal/worker/claude_account_poll.go", "internal/worker/claude_account_poll_test.go",
    "internal/worker/claude_budget.go", "internal/worker/claude_budget_poll_test.go",
    "internal/worker/claude_credits.go", "internal/worker/claude_status.go",
    "scripts/test-claude-ui.cjs", "scripts/check-installer-release.py",
    "scripts/test_ci_installer_release.py",
})


SKILLS_ALLOWED = frozenset({
    'internal/admin/static/webui.css',
    '.github/workflows/release.yml',
    'docs/claude-code.md',
    'docs/telegram-commands.md',
    'internal/admin/static/webui-command-ui.js',
    'internal/admin/static/webui-commands.js',
    'internal/claudeadapter/process.go',
    'internal/claudeadapter/queue.go',
    'internal/claudeadapter/rpc.go',
    'internal/claudeadapter/runtime.go',
    'internal/claudeadapter/runtime_test.go',
    'internal/claudeadapter/skills.go',
    'internal/claudeadapter/skills_test.go',
    'internal/claudeadapter/store.go',
    'internal/codexadapter/claude_skills.go',
    'internal/codexadapter/update_safety.go',
    'internal/gateway/skill_menu.go',
    'internal/gateway/skill_menu_test.go',
    'internal/gateway/telegram_render.go',
    'internal/protocol/messages.go',
    'internal/protocol/skill_menu.go',
    'internal/protocol/skill_menu_test.go',
    'internal/registry/callbacks.go',
    'internal/registry/events.go',
    'internal/registry/skill_callbacks.go',
    'internal/registry/skill_callbacks_test.go',
    'internal/telegramcommands/catalog.go',
    'internal/worker/agent.go',
    'internal/worker/claude_integration_test.go',
    'internal/worker/claude_skills.go',
    'internal/worker/claude_skills_test.go',
    'internal/worker/slash_commands.go',
    'internal/worker/update_activity.go',
    'internal/worker/webui_commands.go',
    'scripts/check-installer-release.py',
    'scripts/test-claude-ui.cjs',
    'scripts/test_ci_installer_release.py',
})


SKILLS_UI_ALLOWED = frozenset({
    ".github/workflows/release.yml", "internal/admin/static/webui-command-ui.js",
    "internal/admin/static/webui.css", "scripts/test-claude-ui.cjs",
    "scripts/check-installer-release.py", "scripts/test_ci_installer_release.py",
})


QUESTIONS_ALLOWED = frozenset({
    ".github/workflows/release.yml", "scripts/check-installer-release.py",
    "scripts/test_ci_installer_release.py", "scripts/test-webui-question-answers.cjs", "scripts/test-webui.cjs",
    "internal/admin/static/webui.js", "internal/admin/webui.go",
    "internal/admin/webui_question_answers.go", "internal/admin/webui_question_answers_test.go",
    "internal/registry/webui_question_answers.go", "internal/registry/webui_question_answers_test.go",
})


WEBUI_ALLOWED = frozenset({
    ".github/workflows/release.yml", "scripts/check-installer-release.py",
    "scripts/test_ci_installer_release.py", "docs/webui.md",
    "internal/admin/static/webui.js", "internal/admin/static/webui.css",
    "scripts/test-webui.cjs", "scripts/test-webui-ios-header.cjs",
})


WORKER_MAINTENANCE_ALLOWED = frozenset({
    '.github/workflows/release.yml',
    'cmd/claude-worker/main.go',
    'cmd/codex-worker/main.go',
    'docs/claude-code.md',
    'docs/operations.md',
    'internal/admin/static/webui-command-ui.js',
    'internal/admin/static/webui-commands.js',
    'internal/admin/static/webui.js',
    'internal/admin/webui_commands.go',
    'internal/admin/webui_commands_test.go',
    'internal/claudeadapter/process.go',
    'internal/claudeadapter/runtime.go',
    'internal/claudeadapter/runtime_test.go',
    'internal/claudeadapter/startup_test.go',
    'internal/gateway/telegram_render.go',
    'internal/gateway/telegram_webhook.go',
    'internal/gateway/telegram_webhook_test.go',
    'internal/gateway/telegram_worker_restart.go',
    'internal/gateway/telegram_worker_restart_test.go',
    'internal/protocol/messages.go',
    'internal/protocol/restart_test.go',
    'internal/registry/callbacks.go',
    'internal/registry/commands.go',
    'internal/registry/worker_restart.go',
    'internal/registry/worker_restart_test.go',
    'internal/telegramcommands/catalog.go',
    'internal/worker/agent.go',
    'internal/worker/restart.go',
    'internal/worker/restart_test.go',
    'internal/workerrestart/restart.go',
    'internal/workerrestart/restart_test.go',
    'package.json',
    'scripts/check-installer-release.py',
    'scripts/test-webui-worker-restart.cjs',
    'scripts/test_ci_installer_release.py',
})


CLAUDE_MCP_ALLOWED = frozenset({
    '.github/workflows/release.yml',
    'docs/claude-code.md',
    'internal/admin/static/webui-command-ui.js',
    'internal/admin/static/webui-commands.js',
    'internal/claudeadapter/mcp.go',
    'internal/claudeadapter/mcp_test.go',
    'internal/claudeadapter/process.go',
    'internal/claudeadapter/rpc.go',
    'internal/claudeadapter/runtime.go',
    'internal/claudeadapter/runtime_test.go',
    'internal/codexadapter/claude_mcp.go',
    'internal/codexadapter/update_safety.go',
    'internal/protocol/claude_mcp.go',
    'internal/protocol/claude_mcp_test.go',
    'internal/telegramcommands/catalog.go',
    'internal/worker/claude_mcp.go',
    'internal/worker/claude_mcp_test.go',
    'internal/worker/slash_commands.go',
    'internal/worker/update_activity.go',
    'package.json',
    'scripts/check-installer-release.py',
    'scripts/test-webui-claude-mcp.cjs',
    'scripts/test_ci_installer_release.py',
})


ARCHIVE_COMPATIBILITY_ALLOWED = frozenset({
    '.github/workflows/release.yml',
    '.github/workflows/native-session-archive.yml',
    'docs/webui.md',
    'internal/admin/static/webui.js',
    'internal/protocol/session_archives.go',
    'internal/registry/webui_session_archives.go',
    'internal/registry/webui_session_archives_test.go',
    'internal/sessionarchive/doc.go',
    'internal/sessionarchive/native.go',
    'internal/sessionarchive/preflight.go',
    'internal/sessionarchive/preflight_test.go',
    'internal/sessionarchive/preflight_native_test.go',
    'internal/sessionarchive/preflight_probe.go',
    'internal/sessionarchive/restore.go',
    'internal/sessionarchive/types.go',
    'internal/sessionarchive/validate.go',
    'internal/sessionarchive/verify.go',
    'internal/sessionarchive/verify_test.go',
    'internal/sessionarchive/verify_provider.go',
    'internal/sessionarchive/verify_provider_test.go',
    'internal/sessionarchive/verify_provider_native_test.go',
    'internal/worker/session_archive.go',
    'internal/worker/session_archive_test.go',
    'scripts/test-webui-session-management.cjs',
    'scripts/check-installer-release.py',
    'scripts/test_ci_installer_release.py',
})


TWARM_MIGRATION_ALLOWED = frozenset({
    'internal/releasemanager/worker_update_request.go',
    '.github/workflows/installer-release-launch.yml',
    '.github/workflows/installer-release-publish.yml',
    '.github/workflows/withdraw-v0632.yml',
    'scripts/test_ci_release_recovery.py',
    'scripts/test_ci_release_runner_retry.py',
    'scripts/test_ci_publish_release.py',
    '.gitattributes',
    '.github/workflows/release.yml',
    'README.md',
    'docs/admin.md',
    'docs/browser-security.md',
    'docs/claude-code.md',
    'docs/installation.md',
    'docs/mact-migration.md',
    'docs/operations.md',
    'docs/overview.md',
    'docs/security-boundaries.md',
    'docs/security-remediation.md',
    'docs/telegram-commands.md',
    'docs/twarm-migration.md',
    'docs/website.md',
    'docs/webui.md',
    'internal/admin/admin.go',
    'internal/admin/origin_test.go',
    'internal/admin/static/app.css',
    'internal/admin/static/app.js',
    'internal/admin/static/index.html',
    'internal/admin/static/twarm_logo+name.svg',
    'internal/admin/static/twarm_logo.svg',
    'internal/admin/static/webui-command-ui.js',
    'internal/admin/static/webui-icon-180.png',
    'internal/admin/static/webui-icon-192.png',
    'internal/admin/static/webui-icon-512.png',
    'internal/admin/static/webui-icon.svg',
    'internal/admin/static/webui-manifest.webmanifest',
    'internal/admin/static/webui-sw.js',
    'internal/admin/static/webui.css',
    'internal/admin/static/webui.html',
    'internal/admin/static/webui.js',
    'internal/admin/webui_pwa.go',
    'internal/admin/webui_pwa_test.go',
    'internal/admin/worker_enrollments.go',
    'internal/admin/worker_enrollments_test.go',
    'internal/claudeadapter/artifacts.go',
    'internal/distribution/bootstrap_test.go',
    'internal/gateway/assets/default-bot-profile.jpg',
    'internal/gateway/telegram_images.go',
    'internal/releasemanager/claude_runtime_apply.go',
    'internal/releasemanager/claude_runtime_wiring_test.go',
    'internal/releasemanager/codex_runtime_wiring_test.go',
    'internal/releasemanager/command_alias_test.go',
    'internal/releasemanager/manager.go',
    'internal/releasemanager/platform.go',
    'internal/releasemanager/release.go',
    'internal/releasemanager/release_test.go',
    'internal/releasemanager/repository.go',
    'internal/releasemanager/repository_test.go',
    'internal/releasemanager/setup_claude.go',
    'internal/releasemanager/setup_gateway_finish_test.go',
    'internal/releasemanager/setup_gateway_https.go',
    'internal/releasemanager/setup_worker_service.go',
    'internal/releasemanager/types.go',
    'internal/releasemanager/update.go',
    'internal/worker/webui.go',
    'scripts/build-brand-assets.mjs',
    'scripts/capture-site-screenshots.cjs',
    'scripts/check-installer-release.py',
    'scripts/install.sh',
    'scripts/test-admin-bots.cjs',
    'scripts/test-admin-ui.cjs',
    'scripts/test-claude-ui.cjs',
    'scripts/test-password-auth.cjs',
    'scripts/test-site.cjs',
    'scripts/test-webui-console-navigation.cjs',
    'scripts/test-webui-notifications.cjs',
    'scripts/test-webui.cjs',
    'scripts/test_ci_installer_release.py',
    'site/README.md',
    'site/assets/favicon.svg',
    'site/assets/screenshots/README.md',
    'site/assets/screenshots/capture.json',
    'site/assets/screenshots/webui-desktop.png',
    'site/assets/screenshots/webui-mobile-sessions.png',
    'site/assets/screenshots/webui-mobile.png',
    'site/assets/site.css',
    'site/assets/twarm_logo+name.svg',
    'site/assets/twarm_logo.svg',
    'site/index.html',
    'twarm_logo+name.svg',
    'twarm_logo.svg',
    'twarm_logos_preview.html',
})


TWARM_CUTOVER_ALLOWED = frozenset({
    '.github/workflows/installer-release-launch.yml',
    '.github/workflows/installer-release-publish.yml',
    '.github/workflows/release.yml',
    '.github/workflows/withdraw-v0632.yml',
    'docs/installation.md',
    'docs/twarm-migration.md',
    'internal/distribution/bootstrap_test.go',
    'internal/releasemanager/repository_test.go',
    'internal/releasemanager/worker_update_request.go',
    'scripts/capture-site-screenshots.cjs',
    'scripts/check-installer-release.py',
    'scripts/install.sh',
    'scripts/test-site.cjs',
    'scripts/test_ci_installer_release.py',
    'scripts/test_ci_publish_release.py',
    'scripts/test_ci_release_recovery.py',
    'scripts/test_ci_release_runner_retry.py',
    'site/assets/screenshots/capture.json',
    'site/assets/screenshots/webui-desktop.png',
    'site/assets/screenshots/webui-mobile.png',
    'site/index.html',
})


BROWSER_PERSISTENCE_ALLOWED = frozenset({
    '.github/workflows/installer-release-launch.yml',
    '.github/workflows/release.yml',
    '.github/workflows/retry-release-runners.yml',
    'docs/overview.md',
    'docs/webui.md',
    'internal/admin/static/webui-browser.js',
    'internal/admin/static/webui.css',
    'internal/admin/static/webui.html',
    'internal/admin/webui_browser.go',
    'internal/admin/webui_browser_test.go',
    'internal/buildinfo/version.go',
    'internal/claudeadapter/browser_test.go',
    'internal/claudeadapter/process.go',
    'internal/claudeadapter/queue.go',
    'internal/claudeadapter/runtime.go',
    'internal/codexadapter/client.go',
    'internal/codexadapter/turn_browser_codex_test.go',
    'internal/codexadapter/types.go',
    'internal/interactive/agent.go',
    'internal/interactive/desktop.go',
    'internal/interactive/manager.go',
    'internal/interactive/mcp.go',
    'internal/interactive/persistence.go',
    'internal/interactive/persistence_test.go',
    'internal/protocol/browser.go',
    'internal/protocol/browser_test.go',
    'internal/worker/agent.go',
    'internal/worker/claude_delete_store.go',
    'internal/worker/claude_runtime.go',
    'internal/worker/runtimes.go',
    'internal/worker/store.go',
    'internal/worker/webui.go',
    'internal/worker/webui_browser.go',
    'internal/worker/webui_browser_codex_test.go',
    'scripts/check-installer-release.py',
    'scripts/test-webui-browser.cjs',
    'scripts/test_ci_installer_release.py',
    'scripts/test_ci_release_runner_retry.py',
})


RECENT_HISTORY_ALLOWED = frozenset({
    '.github/workflows/installer-release-launch.yml',
    '.github/workflows/release.yml',
    '.github/workflows/retry-release-runners.yml',
    'docs/webui.md',
    'internal/admin/static/webui.js',
    'internal/buildinfo/version.go',
    'internal/codexadapter/transcript_page.go',
    'internal/worker/agent.go',
    'internal/worker/connection.go',
    'internal/worker/delete_session.go',
    'internal/worker/session_archive_store.go',
    'internal/worker/store.go',
    'internal/worker/webui.go',
    'internal/worker/webui_history.go',
    'internal/worker/webui_history_cache.go',
    'internal/worker/webui_native_test.go',
    'internal/worker/webui_recent_history.go',
    'internal/worker/webui_recent_history_test.go',
    'internal/worker/webui_tools_test.go',
    'scripts/check-installer-release.py',
    'scripts/test-webui-progressive-history.cjs',
    'scripts/test_ci_installer_release.py',
    'scripts/test_ci_release_runner_retry.py',
})


IDLE_VERIFICATION_ALLOWED = frozenset({
    ".github/workflows/installer-release-launch.yml",
    ".github/workflows/release.yml",
    ".github/workflows/retry-release-runners.yml",
    "internal/buildinfo/version.go",
    "internal/worker/update.go",
    "internal/worker/update_test.go",
    "internal/admin/static/webui.js",
    "scripts/test-webui-progressive-history.cjs",
    "scripts/test-webui-auth.cjs",
    "scripts/test-webui.cjs",
    "scripts/check-installer-release.py",
    "scripts/test_ci_installer_release.py",
    "scripts/test_ci_release_runner_retry.py",
})


RECENT_HISTORY_YAML_PATCH = frozenset({
    "package.json",
    "package-lock.json",
    "internal/admin/static/webui-mermaid-dependencies.json",
    "internal/admin/static/webui-mermaid-runtime.js",
    "internal/admin/static/webui-mermaid-LICENSE.txt",
    "scripts/secrets-allowlist.json",
})
YAML_PATCH_INTEGRITY = "sha512-Ba8qCsNXxvfnGJyExbqwstn5IFwq8XC2HkzWmJasttDy0B+wDPhZ6CfwcSpSUcgjChic8VBPQG0yumFhofT0rQ=="


def verify_recent_history_yaml_patch(base, commit, changed, root):
    """Allow only the reviewed js-yaml security update and regenerated bundle."""
    if not RECENT_HISTORY_YAML_PATCH <= changed:
        raise ScopeError("Incomplete recent-history YAML patch")

    def read(revision, name):
        return json.loads(git("show", f"{revision}:{name}", root=root))

    try:
        manifest = read(base, "package.json")
        lock = read(base, "package-lock.json")
        inventory_path = "internal/admin/static/webui-mermaid-dependencies.json"
        inventory = read(base, inventory_path)
        if (manifest["devDependencies"]["js-yaml"] != "4.3.2"
                or lock["packages"][""]["devDependencies"]["js-yaml"] != "4.3.2"
                or lock["packages"]["node_modules/js-yaml"]["version"] != "4.3.2"):
            raise ScopeError("Unexpected baseline YAML dependency")
        manifest["devDependencies"]["js-yaml"] = "4.3.3"
        lock["packages"][""]["devDependencies"]["js-yaml"] = "4.3.3"
        lock["packages"]["node_modules/js-yaml"].update({
            "version": "4.3.3",
            "resolved": "https://registry.npmjs.org/js-yaml/-/js-yaml-4.3.3.tgz",
            "integrity": YAML_PATCH_INTEGRITY,
        })
        matches = [item for item in inventory["packages"] if item.get("name") == "js-yaml"]
        if len(matches) != 1 or matches[0].get("version") != "4.3.2":
            raise ScopeError("Unexpected baseline shipped YAML dependency")
        matches[0]["version"] = "4.3.3"
        # This generated bundle has an already-reviewed generic-key false
        # positive. Bind the only new exception to its reproducible Git blob.
        policy_path = "scripts/secrets-allowlist.json"
        policy = read(base, policy_path)
        bundle = git("show", f"{commit}:internal/admin/static/webui-mermaid-runtime.js", root=root)
        policy["current"].append({
            "fingerprint": "files/internal/admin/static/webui-mermaid-runtime.js:generic-api-key:594",
            "sha256": hashlib.sha256(bundle).hexdigest(),
        })
        if (policy != read(commit, policy_path)
                or manifest != read(commit, "package.json")
                or lock != read(commit, "package-lock.json")
                or inventory != read(commit, inventory_path)):
            raise ScopeError("Unexpected dependency changes in the focused YAML patch")
    except (KeyError, TypeError, ValueError, subprocess.SubprocessError) as exc:
        raise ScopeError("Could not verify the focused YAML patch") from exc


class ScopeError(Exception):
    pass


def git(*arguments, root=ROOT):
    return subprocess.check_output(["git", *arguments], cwd=root, stderr=subprocess.DEVNULL)


def validate(tag, baseline, commit, latest, root=ROOT, scope="installer"):
    if scope not in ("installer", "claude-compaction", "claude-usage", "claude-skills", "claude-skills-ui", "webui-questions", "webui", "worker-maintenance", "claude-mcp", "archive-compatibility", "twarm-migration", "twarm-cutover", "browser-persistence", "recent-history", "idle-verification"):
        raise ScopeError("Unknown focused release scope")
    target = STABLE.fullmatch(tag)
    previous = STABLE.fullmatch(baseline)
    if not target or not previous or tuple(map(int, target.groups())) <= tuple(map(int, previous.groups())):
        raise ScopeError("Expected a stable release newer than its stable baseline")
    if latest != baseline:
        raise ScopeError("Baseline must be the latest published release")
    if not re.fullmatch(r"[0-9a-f]{40}", commit):
        raise ScopeError("Invalid expected commit")
    head = git("rev-parse", "HEAD", root=root).decode().strip()
    tagged = git("rev-parse", f"refs/tags/{tag}^{{commit}}", root=root).decode().strip()
    base = git("rev-parse", f"refs/tags/{baseline}^{{commit}}", root=root).decode().strip()
    if head != commit or tagged != commit or base == commit:
        raise ScopeError("Target tag, checked-out commit and baseline do not describe a new release")
    subprocess.run(["git", "merge-base", "--is-ancestor", base, commit], cwd=root,
                   stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=True)
    names = git("diff", "--name-only", "--no-renames", "-z", base, commit, "--", root=root).split(b"\0")
    changed = {name.decode("utf-8", errors="strict") for name in names if name}
    allowed = {"installer": ALLOWED, "claude-compaction": COMPACTION_ALLOWED, "claude-usage": USAGE_ALLOWED, "claude-skills": SKILLS_ALLOWED, "claude-skills-ui": SKILLS_UI_ALLOWED, "webui-questions": QUESTIONS_ALLOWED, "webui": WEBUI_ALLOWED, "worker-maintenance": WORKER_MAINTENANCE_ALLOWED, "claude-mcp": CLAUDE_MCP_ALLOWED, "archive-compatibility": ARCHIVE_COMPATIBILITY_ALLOWED, "twarm-migration": TWARM_MIGRATION_ALLOWED, "twarm-cutover": TWARM_CUTOVER_ALLOWED, "browser-persistence": BROWSER_PERSISTENCE_ALLOWED, "recent-history": RECENT_HISTORY_ALLOWED, "idle-verification": IDLE_VERIFICATION_ALLOWED}[scope] | {f"docs/releases/{tag}.md"}
    if scope == "recent-history" and changed & RECENT_HISTORY_YAML_PATCH:
        verify_recent_history_yaml_patch(base, commit, changed, root)
        allowed |= RECENT_HISTORY_YAML_PATCH
    if not changed or changed - allowed:
        raise ScopeError("Focused release contains an empty or out-of-scope change set")
    # Even an allowed path must remain an ordinary file, never executable
    # indirection through a Git symlink or submodule.
    entries = git("ls-tree", "-r", "-z", commit, "--", *sorted(changed), root=root).split(b"\0")
    if any(entry.split(b" ", 1)[0] not in (b"100644", b"100755") for entry in entries if entry):
        raise ScopeError("Focused release contains a symlink or submodule")
    return changed


def latest_release(repository):
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*", repository):
        raise ScopeError("Invalid repository")
    result = subprocess.run(["gh", "api", "--hostname", "github.com",
                             f"repos/{repository}/releases/latest"],
                            capture_output=True, timeout=30, check=True)
    release = json.loads(result.stdout)
    if (release.get("draft") is not False or release.get("prerelease") is not False
            or not isinstance(release.get("tag_name"), str)):
        raise ScopeError("Latest release is not published and stable")
    return release["tag_name"]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("repo", "tag", "baseline", "commit"):
        parser.add_argument("--" + name, required=True)
    parser.add_argument("--scope", choices=("installer", "claude-compaction", "claude-usage", "claude-skills", "claude-skills-ui", "webui-questions", "webui", "worker-maintenance", "claude-mcp", "archive-compatibility", "twarm-migration", "twarm-cutover", "browser-persistence", "recent-history", "idle-verification"), default="installer")
    args = parser.parse_args()
    try:
        changed = validate(args.tag, args.baseline, args.commit, latest_release(args.repo), scope=args.scope)
    except (ScopeError, subprocess.SubprocessError, OSError, ValueError, AttributeError):
        print("Focused release scope was not proven; refusing reduced checks.", file=sys.stderr)
        return 1
    print(f"Verified {args.scope} release scope: {len(changed)} allowed files.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
