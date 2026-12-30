package deploy_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

// These tests read the manifests as Kubernetes would: strictly decoded into the
// real API types, so a misspelt field is an error rather than silently ignored.
// They then check the things that have to agree across files, which no single
// `kubectl apply --dry-run` would catch.

// docs splits a multi-document YAML file.
func docs(t *testing.T, file string) [][]byte {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var out [][]byte
	for _, d := range bytes.Split(b, []byte("\n---")) {
		if len(bytes.TrimSpace(d)) > 0 {
			out = append(out, d)
		}
	}
	return out
}

// strict decodes one document into v, rejecting unknown fields.
func strict(t *testing.T, doc []byte, v any) {
	t.Helper()
	if err := yaml.UnmarshalStrict(doc, v); err != nil {
		t.Fatalf("decoding:\n%s\n%v", doc, err)
	}
}

func daemonSet(t *testing.T) appsv1.DaemonSet {
	t.Helper()
	var ds appsv1.DaemonSet
	strict(t, docs(t, "daemonset.yaml")[0], &ds)
	return ds
}

func controllerDeployment(t *testing.T) appsv1.Deployment {
	t.Helper()
	for _, d := range docs(t, "controller-deployment.yaml") {
		if strings.Contains(string(d), "kind: Deployment") {
			var dep appsv1.Deployment
			strict(t, d, &dep)
			return dep
		}
	}
	t.Fatal("no Deployment in controller-deployment.yaml")
	return appsv1.Deployment{}
}

// flagValue returns the value of --name=value among args.
func flagValue(args []string, name string) (string, bool) {
	for _, a := range args {
		if v, ok := strings.CutPrefix(a, "--"+name+"="); ok {
			return v, true
		}
	}
	return "", false
}

func TestEveryManifestDecodesStrictly(t *testing.T) {
	for _, f := range []string{"rbac.yaml", "daemonset.yaml", "controller-deployment.yaml"} {
		for _, d := range docs(t, f) {
			var meta struct {
				Kind string `json:"kind"`
			}
			if err := yaml.Unmarshal(d, &meta); err != nil {
				t.Fatalf("%s: %v", f, err)
			}
			var target any
			switch meta.Kind {
			case "DaemonSet":
				target = &appsv1.DaemonSet{}
			case "Deployment":
				target = &appsv1.Deployment{}
			case "Service":
				target = &corev1.Service{}
			case "ServiceAccount":
				target = &corev1.ServiceAccount{}
			case "Namespace":
				target = &corev1.Namespace{}
			case "ClusterRole":
				target = &rbacv1.ClusterRole{}
			case "ClusterRoleBinding":
				target = &rbacv1.ClusterRoleBinding{}
			case "Role":
				target = &rbacv1.Role{}
			case "RoleBinding":
				target = &rbacv1.RoleBinding{}
			default:
				t.Errorf("%s: no decoder for kind %q; add one so it is checked", f, meta.Kind)
				continue
			}
			strict(t, d, target)
		}
	}
}

// The controller dials the agents on --agent-port; the agent listens on
// --listen and publishes the same port on the host. Any drift between the three
// leaves the controller talking to nothing.
func TestAgentPortAgreesAcrossTheManifests(t *testing.T) {
	ds := daemonSet(t)
	agent := ds.Spec.Template.Spec.Containers[0]

	listen, ok := flagValue(agent.Args, "listen")
	if !ok {
		t.Fatal("the agent has no --listen argument")
	}
	port := strings.TrimPrefix(listen, ":")
	if port == "9100" {
		t.Error("the agent uses 9100, node-exporter's default port, which it collides with under hostNetwork")
	}

	if len(agent.Ports) != 1 {
		t.Fatalf("the agent declares %d ports, want 1", len(agent.Ports))
	}
	p := agent.Ports[0]
	if got := itoa(p.ContainerPort); got != port || itoa(p.HostPort) != port {
		t.Errorf("--listen=%s but containerPort=%d hostPort=%d", listen, p.ContainerPort, p.HostPort)
	}

	ctrl := controllerDeployment(t).Spec.Template.Spec.Containers[0]
	agentPort, ok := flagValue(ctrl.Args, "agent-port")
	if !ok || agentPort != port {
		t.Errorf("the controller dials --agent-port=%q but the agent listens on %s", agentPort, port)
	}

	for _, probe := range []*corev1.Probe{agent.ReadinessProbe, agent.LivenessProbe} {
		if probe == nil || probe.TCPSocket == nil || itoa(probe.TCPSocket.Port.IntVal) != port {
			t.Errorf("the agent's probes must check port %s: %+v", port, probe)
		}
	}
}

func itoa(n int32) string {
	if n == 0 {
		return ""
	}
	return strconv.Itoa(int(n))
}

// Both binaries refuse to start without credentials, so the manifests must
// supply them, from a Secret whose keys they actually mount.
func TestCredentialsAreWiredFromTheSecret(t *testing.T) {
	agentSpec := daemonSet(t).Spec.Template.Spec
	ctrlSpec := controllerDeployment(t).Spec.Template.Spec

	agentToken, ok := flagValue(agentSpec.Containers[0].Args, "auth-token-file")
	if !ok {
		t.Fatal("the agent is started without --auth-token-file and would refuse to run")
	}
	apiToken, ok1 := flagValue(ctrlSpec.Containers[0].Args, "auth-token-file")
	agentSide, ok2 := flagValue(ctrlSpec.Containers[0].Args, "agent-token-file")
	if !ok1 || !ok2 {
		t.Fatalf("the controller needs --auth-token-file and --agent-token-file (got %v)", ctrlSpec.Containers[0].Args)
	}

	// Each file the binaries read must be a file the Secret volume provides.
	provides := func(spec corev1.PodSpec, mount string) map[string]bool {
		out := map[string]bool{}
		for _, v := range spec.Volumes {
			if v.Secret == nil || v.Secret.SecretName != "epochd-auth" {
				continue
			}
			var m *corev1.VolumeMount
			for i := range spec.Containers[0].VolumeMounts {
				if spec.Containers[0].VolumeMounts[i].Name == v.Name {
					m = &spec.Containers[0].VolumeMounts[i]
				}
			}
			if m == nil {
				t.Fatalf("volume %q is never mounted", v.Name)
			}
			if len(v.Secret.Items) == 0 { // whole Secret: every key becomes a file
				out[m.MountPath+"/api-token"] = true
				out[m.MountPath+"/agent-token"] = true
			}
			for _, it := range v.Secret.Items {
				out[m.MountPath+"/"+it.Path] = true
				if it.Key != "agent-token" && it.Key != "api-token" {
					t.Errorf("volume projects key %q, which the Makefile's secret target never creates", it.Key)
				}
			}
		}
		return out
	}
	if got := provides(agentSpec, ""); !got[agentToken] {
		t.Errorf("the agent reads %s but its Secret volume provides %v", agentToken, got)
	}
	ctrlFiles := provides(ctrlSpec, "")
	for _, f := range []string{apiToken, agentSide} {
		if !ctrlFiles[f] {
			t.Errorf("the controller reads %s but its Secret volume provides %v", f, ctrlFiles)
		}
	}

	// The agent must not be handed the token API clients use.
	for f := range provides(agentSpec, "") {
		if strings.HasSuffix(f, "api-token") {
			t.Errorf("the agent can read the controller's API token (%s)", f)
		}
	}
}

// Events the controller posts need the permission to create them, or the API
// server drops them without a word.
func TestControllerMayPostEvents(t *testing.T) {
	for _, d := range docs(t, "rbac.yaml") {
		if !strings.Contains(string(d), "kind: ClusterRole\n") {
			continue
		}
		var cr rbacv1.ClusterRole
		strict(t, d, &cr)
		for _, r := range cr.Rules {
			for _, res := range r.Resources {
				if res == "events" && contains(r.Verbs, "create") && contains(r.Verbs, "patch") {
					return
				}
			}
		}
		t.Errorf("ClusterRole %s cannot create and patch events: %+v", cr.Name, cr.Rules)
		return
	}
	t.Fatal("no ClusterRole found")
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

// A rolling update would briefly run two controllers that both sweep, persist to
// the same ConfigMap and inject into the same pods.
func TestControllerIsNeverRunTwice(t *testing.T) {
	dep := controllerDeployment(t)
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 1 {
		t.Errorf("replicas = %v, want 1", dep.Spec.Replicas)
	}
	if dep.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
		t.Errorf("strategy = %q, want Recreate", dep.Spec.Strategy.Type)
	}
}

// The agent can ptrace any process on its node, so it gets the one capability that
// takes and nothing else. This was privileged: true until the end-to-end suite
// showed CAP_SYS_PTRACE is sufficient; a regression to a broader context should be
// a conscious change, not an edit that slips through.
func TestAgentIsNotPrivileged(t *testing.T) {
	sc := daemonSet(t).Spec.Template.Spec.Containers[0].SecurityContext
	if sc == nil {
		t.Fatal("the agent has no securityContext")
	}
	if sc.Privileged != nil && *sc.Privileged {
		t.Error("the agent is privileged; CAP_SYS_PTRACE is enough")
	}
	if sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
		t.Error("allowPrivilegeEscalation must be false")
	}
	if sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem {
		t.Error("the root filesystem should be read-only")
	}
	if sc.SeccompProfile == nil || sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Errorf("seccompProfile = %+v, want RuntimeDefault", sc.SeccompProfile)
	}
	if sc.Capabilities == nil {
		t.Fatal("no capabilities block")
	}
	var drop, add []string
	for _, c := range sc.Capabilities.Drop {
		drop = append(drop, string(c))
	}
	for _, c := range sc.Capabilities.Add {
		add = append(add, string(c))
	}
	if !contains(drop, "ALL") {
		t.Errorf("capabilities.drop = %v, want ALL", drop)
	}
	if len(add) != 1 || add[0] != "SYS_PTRACE" {
		t.Errorf("capabilities.add = %v, want exactly [SYS_PTRACE]", add)
	}
}

// The agent does not talk to the Kubernetes API, so a token for it could only be stolen.
func TestAgentGetsNoAPIToken(t *testing.T) {
	spec := daemonSet(t).Spec.Template.Spec
	if spec.AutomountServiceAccountToken == nil || *spec.AutomountServiceAccountToken {
		t.Error("the agent's pod is given a Kubernetes API token; set automountServiceAccountToken: false")
	}
	// The controller does need one.
	if a := controllerDeployment(t).Spec.Template.Spec.AutomountServiceAccountToken; a != nil && !*a {
		t.Error("the controller's pod gets no Kubernetes API token")
	}
}

// Kubernetes refuses to start a pod that must not run as root from an image that names
// no user, or names it other than by number.
func TestControllerDoesNotRunAsRoot(t *testing.T) {
	sc := controllerDeployment(t).Spec.Template.Spec.SecurityContext
	if sc == nil || sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot {
		t.Error("runAsNonRoot must be true")
	}
	b, err := os.ReadFile("../Dockerfile.controller")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^USER [1-9][0-9]*(:[0-9]+)?$`).Match(b) {
		t.Error("Dockerfile.controller has no USER with a number other than 0")
	}
}

// The release attaches this file, and the install instructions apply it.
func TestReleaseInstallManifestPinsTheImages(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	out, err := exec.Command("bash", "../scripts/install-manifest.sh", "v1.2.3").Output()
	if err != nil {
		t.Fatalf("install-manifest.sh: %v", err)
	}
	s := string(out)
	for _, want := range []string{
		"image: ghcr.io/bkaznowski/epochd-agent:v1.2.3",
		"image: ghcr.io/bkaznowski/epochd-controller:v1.2.3",
		"kind: Namespace",
		"kind: DaemonSet",
		"kind: Deployment",
		"kind: Service\n",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("the install manifest lacks %q", want)
		}
	}
	if strings.Index(s, "kind: Namespace") > strings.Index(s, "kind: ServiceAccount") {
		t.Error("the Namespace must come before what goes in it")
	}
}

// Without its RBAC or its agent, an install manifest must not be made at all.
func TestInstallManifestFailsWithoutOneOfItsFiles(t *testing.T) {
	files := []string{"rbac.yaml", "daemonset.yaml", "controller-deployment.yaml"}
	for _, missing := range files {
		dir := t.TempDir()
		for _, f := range files {
			if f == missing {
				continue
			}
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, f), b, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		out, err := exec.Command("bash", "../scripts/install-manifest.sh", "v1.2.3", dir).Output()
		if err == nil || len(out) != 0 {
			t.Errorf("without %s: err = %v and %d bytes of manifest, want an error and none", missing, err, len(out))
		}
	}
}

func TestCoverageNeedsBothProfiles(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	root := write("root.out", "mode: atomic\ngithub.com/bkaznowski/epochd/pkg/api/api.go:1.1,2.2 1 1\n")
	faketime := write("faketime.out", "mode: atomic\ngithub.com/bkaznowski/epochd/pkg/faketime/clock.go:1.1,2.2 1 0\n")
	empty := write("empty.out", "")
	coverage := func(a, b string) (string, error) {
		cmd := exec.Command("bash", "../scripts/coverage.sh", a, b, filepath.Join(dir, "out"))
		cmd.Env = append(os.Environ(), "PRINT_COVERPKG=")
		out, err := cmd.Output()
		return strings.TrimSpace(string(out)), err
	}
	if got, err := coverage(root, faketime); err != nil || got != "50.0" {
		t.Errorf("coverage of both = %q, %v, want 50.0", got, err)
	}
	for _, bad := range []string{filepath.Join(dir, "absent.out"), empty} {
		if got, err := coverage(root, bad); err == nil {
			t.Errorf("without the faketime profile it reported %q, want an error", got)
		}
		if got, err := coverage(bad, faketime); err == nil {
			t.Errorf("without the root profile it reported %q, want an error", got)
		}
	}
}

// The release workflow runs this on the real files, so it has to find the example in each.
func TestDocsVersionUpdatesTheActionExample(t *testing.T) {
	for _, path := range []string{"../docs/cli.html", "../README.md"} {
		t.Run(path, func(t *testing.T) { testDocsVersion(t, path) })
	}
}

func testDocsVersion(t *testing.T, path string) {
	page, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	set := func(version, content string) (string, error) {
		file := t.TempDir() + "/page.html"
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		runErr := exec.Command("bash", "../scripts/docs-version.sh", version, file).Run()
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		return string(b), runErr
	}

	got, err := set("v12.34.56", string(page))
	if err != nil {
		t.Fatalf("docs-version.sh: %v", err)
	}
	if !strings.Contains(got, "uses: bkaznowski/epochd@v12.34.56\n") {
		t.Error("the example does not have the new version")
	}
	if a, b := strings.Count(got, "\n"), strings.Count(string(page), "\n"); a != b {
		t.Errorf("the page went from %d lines to %d", b, a)
	}
	if _, err := set("v1.2.3", "no example here"); err == nil {
		t.Error("want an error for a page without the example")
	}
	if _, err := set("latest", string(page)); err == nil {
		t.Error("want an error for something that is not a version")
	}
}
