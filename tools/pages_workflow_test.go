package tools

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// The Pages workflow: every action pinned by its commit (with the
// version as a comment), no permissions but the job's three, no
// secrets, no pull_request trigger, checkout without credentials, the
// check run from the tag's tools, pre-releases published like finals
// (no prerelease condition, their tags accepted); the old release
// workflow is gone.
func TestPagesWorkflow(t *testing.T) {
	b, err := os.ReadFile("../.github/workflows/pages.yml")
	if err != nil {
		t.Fatal(err)
	}
	wf := string(b)
	uses := regexp.MustCompile(`(?m)^\s*(?:-\s+)?uses:\s*(\S+)(.*)$`).FindAllStringSubmatch(wf, -1)
	if len(uses) != 3 {
		t.Errorf("%d uses:, want 3 (checkout, upload-pages-artifact, deploy-pages)", len(uses))
	}
	pin := regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+@[0-9a-f]{40}$`)
	for _, u := range uses {
		if !pin.MatchString(u[1]) || !regexp.MustCompile(`^\s+# v\d+\.\d+\.\d+$`).MatchString(u[2]) {
			t.Errorf("not pinned by a commit with its version: uses: %s%s", u[1], u[2])
		}
	}
	for _, w := range []string{
		"\npermissions: {}\n",
		"    permissions:\n      contents: read\n      pages: write\n      id-token: write\n    environment:\n      name: github-pages\n",
		"\nconcurrency:\n  group: pages\n",
		"  release:\n    types: [published]\n  workflow_dispatch:\n",
		"grep -Eqx 'v(0|[1-9][0-9]*)\\.(0|[1-9][0-9]*)\\.(0|[1-9][0-9]*)(-(alpha|beta|rc)\\.[1-9][0-9]*)?' ||\n",
		"          ref: refs/tags/${{ env.TAG }}\n          persist-credentials: false\n",
		"run: tools/pages-check.sh --gh \"$GITHUB_REPOSITORY\" \"$TAG\" \"$RUNNER_TEMP/releases\" \"$RUNNER_TEMP/site\"\n",
		"          path: ${{ runner.temp }}/site\n",
	} {
		if !strings.Contains(wf, w) {
			t.Errorf("pages.yml lacks %q", w)
		}
	}
	if n := strings.Count(wf, "permissions:"); n != 2 {
		t.Errorf("%d permissions: blocks, want 2 (top level, the job)", n)
	}
	// The tag check is relversion of tools/repo-site.sh, with its v.
	site, err := os.ReadFile("repo-site.sh")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^relversion='\^(.*)\$'$`).FindStringSubmatch(string(site))
	if m == nil {
		t.Fatal("tools/repo-site.sh has no relversion")
	}
	if w := "grep -Eqx 'v" + m[1] + "' ||\n"; !strings.Contains(wf, w) {
		t.Errorf("pages.yml lacks the tag check %q", w)
	}
	for _, bad := range []string{"pull_request", "secrets.", "write-all", "read-all", "contents: write", "prerelease", "\n    if:"} {
		if strings.Contains(wf, bad) {
			t.Errorf("pages.yml has %q", bad)
		}
	}
	// No ${{ }} inside a run: script (the tag goes in through env).
	inRun := false
	for _, l := range strings.Split(wf, "\n") {
		tl := strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(tl, "run:") || strings.HasPrefix(tl, "- run:"):
			inRun = true
			if strings.Contains(tl, "${{") {
				t.Errorf("${{ }} in a run: %s", tl)
			}
		case strings.HasPrefix(tl, "- ") || (tl != "" && !strings.HasPrefix(l, "          ")):
			inRun = false
		case inRun && strings.Contains(tl, "${{"):
			t.Errorf("${{ }} in a run: script: %s", tl)
		}
	}
	if _, err := os.Stat("../.github/workflows/release.yml"); err == nil {
		t.Error("the old release workflow is still there")
	}
}
