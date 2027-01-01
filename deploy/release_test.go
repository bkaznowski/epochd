package deploy_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// The release workflow only ever runs for real, so these tests run the scripts of its
// steps as GitHub does, with stand-ins for the commands that reach the outside.

// releaseStep returns the script of a step of the release job, and the shell that GitHub
// runs it with.
func releaseStep(t *testing.T, name string) (script string, shell []string) {
	t.Helper()
	b, err := os.ReadFile("../.github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Defaults struct {
			Run struct{ Shell string }
		}
		Jobs map[string]struct {
			Steps []struct{ Name, Run, Shell string }
		}
	}
	if err := yaml.Unmarshal(b, &workflow); err != nil {
		t.Fatal(err)
	}
	for _, step := range workflow.Jobs["release"].Steps {
		if step.Name != name {
			continue
		}
		if step.Shell == "" {
			step.Shell = workflow.Defaults.Run.Shell
		}
		switch step.Shell {
		case "": // the default differs from naming bash: it has no pipefail
			return step.Run, []string{"bash", "-e"}
		case "bash":
			return step.Run, []string{"bash", "--noprofile", "--norc", "-eo", "pipefail"}
		}
		t.Fatalf("step %q has shell %q, which this test does not know", name, step.Shell)
	}
	t.Fatalf("the release job has no step %q", name)
	return "", nil
}

// Stands in for gh. It lists the tags in $TAGS, and logs what would change something. In
// $BROKEN, listing them fails as it does when the API has a bad moment.
const fakeGH = `#!/usr/bin/env bash
if [ "$1" = api ]; then
  if [ -n "$BROKEN" ]; then echo "gh: HTTP 502" >&2; exit 1; fi
  for tag in $TAGS; do
    case "$tag" in "${2#*/matching-refs/tags/}"*) echo "$tag" ;; esac
  done
  exit
fi
if [ "$1 $2" = "release view" ]; then exit 1; fi # no page yet
if [ "$1 $2" = "attestation verify" ]; then
  echo "gh $*" >> "$LOG"
  [[ -z "$UNSIGNED" || "$3" != *"$UNSIGNED"* ]]; exit
fi
echo "gh $*" >> "$LOG"
`

const fakeDocker = `#!/usr/bin/env bash
case "$*" in
  *"imagetools inspect --raw"*)
    echo '{"manifests":[{"platform":{"architecture":"amd64"}},{"platform":{"architecture":"arm64"}}]}'; exit ;;
  *"imagetools inspect --format"*) echo "sha256:abc"; exit ;;
esac
echo "docker $*" >> "$LOG"
`

// runReleaseStep runs a step and returns what it wrote to GITHUB_OUTPUT, and the commands
// that would have changed something.
func runReleaseStep(t *testing.T, step string, env ...string) (output, log string, err error) {
	t.Helper()
	for _, need := range []string{"bash", "awk", "sort"} {
		if _, err := exec.LookPath(need); err != nil {
			t.Skipf("%s not available", need)
		}
	}
	dir := t.TempDir()
	for name, content := range map[string]string{"gh": fakeGH, "docker": fakeDocker} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	script, shell := releaseStep(t, step)
	file := filepath.Join(dir, "script.sh")
	if err := os.WriteFile(file, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(shell[0], append(shell[1:], file)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GITHUB_OUTPUT="+filepath.Join(dir, "output"), "LOG="+filepath.Join(dir, "log"),
		"RUNNER_TEMP="+dir, "GITHUB_REPOSITORY=owner/repo", "OWNER=owner", "BROKEN=")
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	t.Logf("%s: err %v\n%s", step, err, out)
	read := func(name string) string {
		b, readErr := os.ReadFile(filepath.Join(dir, name))
		if readErr != nil && !os.IsNotExist(readErr) {
			t.Fatal(readErr)
		}
		return string(b)
	}
	return read("output"), read("log"), err
}

const releasedTags = "v0.9.0 v0.10.0 v0.28.0 v0.29.0 v0.30.0-rc1 vendor " +
	"pkg/faketime/v0.9.0 pkg/faketime/v0.28.0 pkg/faketime/v0.29.0"

func TestReleaseNotesStartAtTheReleaseBefore(t *testing.T) {
	for _, tc := range []struct{ name, version, tags, want string }{
		{"a new release", "v0.30.0", releasedTags, "root=v0.29.0\nfaketime=pkg/faketime/v0.29.0\n"},
		{"finishing the newest", "v0.29.0", releasedTags, "root=v0.28.0\nfaketime=pkg/faketime/v0.28.0\n"},
		{"finishing an older one", "v0.28.0", releasedTags, "root=v0.10.0\nfaketime=pkg/faketime/v0.9.0\n"},
		{"the first release", "v0.1.0", "", "root=\nfaketime=\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _, err := runReleaseStep(t, "Find the previous release tags", "VERSION="+tc.version, "TAGS="+tc.tags)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("outputs:\n%swant:\n%s", got, tc.want)
			}
		})
	}

	// Not knowing is not the same as there being none.
	if got, _, err := runReleaseStep(t, "Find the previous release tags", "VERSION=v0.30.0", "TAGS="+releasedTags, "BROKEN=1"); err == nil {
		t.Errorf("the step passed although the tags could not be listed, with outputs:\n%s", got)
	}
}

func TestOnlyTheNewestReleaseBecomesLatest(t *testing.T) {
	const step = "Create GitHub releases"
	const tags = "v0.9.0 v0.10.0 v0.28.0 v0.29.0"
	env := func(version string, more ...string) []string {
		return append([]string{"VERSION=" + version, "TAGS=" + tags, "PREV_ROOT=v0.9.0", "PREV_FAKETIME="}, more...)
	}
	const markLatest = "gh release edit v0.29.0 --latest\n"

	output, log, err := runReleaseStep(t, step, env("v0.29.0")...)
	if err != nil {
		t.Fatal(err)
	}
	if output != "latest=true\n" || !strings.Contains(log, markLatest) ||
		!strings.Contains(log, "docker buildx imagetools create --tag ghcr.io/owner/epochd-cli:latest ghcr.io/owner/epochd-cli:v0.29.0\n") {
		t.Errorf("the newest release was not made the latest; outputs %q, commands:\n%s", output, log)
	}
	if !strings.Contains(log, "gh release create v0.29.0 --verify-tag --latest=false --title epochd v0.29.0 --generate-notes --notes-start-tag v0.9.0\n") {
		t.Errorf("the release page was not created as expected:\n%s", log)
	}

	output, log, err = runReleaseStep(t, step, env("v0.28.0")...)
	if err != nil {
		t.Fatal(err)
	}
	if output != "" || strings.Contains(log, "release edit") || strings.Contains(log, "docker") {
		t.Errorf("an older release was made the latest; outputs %q, commands:\n%s", output, log)
	}

	// The site, :latest and releases/latest all follow from this, so passing without
	// knowing would leave them behind and nobody told.
	if output, _, err = runReleaseStep(t, step, env("v0.29.0", "BROKEN=1")...); err == nil {
		t.Errorf("the step passed although the tags could not be listed (outputs %q)", output)
	}
	if output, _, err = runReleaseStep(t, step, env("v0.29.0", "TAGS=")...); err == nil {
		t.Errorf("the step passed although no tag was listed (outputs %q)", output)
	}
}

// CI signs the agent and controller images, and people are told that they can verify them.
func TestReleaseRefusesImagesThatAreNotSigned(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available")
	}
	const step = "Images for the released commit must exist"
	env := []string{"VERSION=v0.30.0", "GITHUB_SHA=1234", "RESUME="}

	output, log, err := runReleaseStep(t, step, env...)
	if err != nil || output != "commit=1234\n" {
		t.Errorf("signed images: outputs %q, err %v", output, err)
	}
	for _, name := range []string{"agent", "controller"} {
		want := "gh attestation verify oci://ghcr.io/owner/epochd-" + name + "@sha256:abc --repo owner/repo" +
			" --signer-workflow owner/repo/.github/workflows/ci.yml --source-digest 1234\n"
		if !strings.Contains(log, want) {
			t.Errorf("the %s image was not verified as it should be:\n%swant:\n%s", name, log, want)
		}
		if output, _, err := runReleaseStep(t, step, append(env, "UNSIGNED=epochd-"+name)...); err == nil || output != "" {
			t.Errorf("the step passed although the %s image is not signed (outputs %q)", name, output)
		}
	}
}

// The images are signed by the digest of the one just pushed, in the job that pushes it.
func TestPublishedImagesAreSigned(t *testing.T) {
	for _, tc := range []struct {
		workflow, job string
		images        map[string]string // and the steps that push each
	}{
		{"ci.yml", "publish-images", map[string]string{"agent": "agent agent-again", "controller": "controller controller-again"}},
		{"release.yml", "release", map[string]string{"cli": "cli"}},
	} {
		b, err := os.ReadFile("../.github/workflows/" + tc.workflow)
		if err != nil {
			t.Fatal(err)
		}
		var workflow struct {
			Jobs map[string]struct {
				Permissions map[string]string
				Steps       []struct {
					ID, Uses string
					With     map[string]any
				}
			}
		}
		if err := yaml.Unmarshal(b, &workflow); err != nil {
			t.Fatal(err)
		}
		job := workflow.Jobs[tc.job]
		for _, p := range []string{"id-token", "attestations"} {
			if job.Permissions[p] != "write" {
				t.Errorf("%s: job %s has no %s: write, which signing needs", tc.workflow, tc.job, p)
			}
		}
		for image, pushes := range tc.images {
			earlier := map[string]bool{}
			signed := false
			for _, step := range job.Steps {
				earlier[step.ID] = true
				name, _ := step.With["subject-name"].(string)
				if !strings.HasPrefix(step.Uses, "actions/attest@") || !strings.HasSuffix(name, "/epochd-"+image) {
					continue
				}
				signed = true
				digest, _ := step.With["subject-digest"].(string)
				for _, id := range strings.Fields(pushes) {
					if !earlier[id] || !strings.Contains(digest, "steps."+id+".outputs.digest") {
						t.Errorf("%s: the %s image is signed without the digest of step %q", tc.workflow, image, id)
					}
				}
			}
			if !signed {
				t.Errorf("%s: the %s image is not signed", tc.workflow, image)
			}
		}
	}
}

// People are told that they can verify the downloads, so each has to be signed, and before
// anything is published: a release must not stop half-way because signing failed.
func TestReleaseSignsWhatItPublishes(t *testing.T) {
	b, err := os.ReadFile("../.github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Permissions map[string]string
			Steps       []struct {
				Name, Run, Uses string
				With            map[string]any
			}
		}
	}
	if err := yaml.Unmarshal(b, &workflow); err != nil {
		t.Fatal(err)
	}
	job := workflow.Jobs["release"]
	for _, p := range []string{"id-token", "attestations"} {
		if job.Permissions[p] != "write" {
			t.Errorf("the release job has no %s: write, which signing needs", p)
		}
	}
	var signed string
	for _, step := range job.Steps {
		switch {
		case strings.HasPrefix(step.Uses, "actions/attest@"):
			if path, ok := step.With["subject-path"].(string); ok {
				signed = path
			}
		case step.Name == "Publish tags and commit" && signed == "":
			t.Error("the downloads are not signed before the tags are published")
		case strings.Contains(step.Run, "gh release upload"):
			for _, file := range []string{"/install.yaml", "/dist/*.tar.gz"} {
				if !strings.Contains(step.Run, file) || !strings.Contains(signed, file) {
					t.Errorf("%s has to be both signed and uploaded", file)
				}
			}
		}
	}
}
