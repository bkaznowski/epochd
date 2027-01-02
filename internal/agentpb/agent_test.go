package agentpb

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The committed code must come from the committed source: fails when that, or the Dockerfile
// with the versions of the generators, was edited without running generate.sh.
func TestGeneratedCodeMatchesItsSource(t *testing.T) {
	const sums = "agent.sha256"
	recorded, err := os.ReadFile(sums)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{}
	for line := range strings.Lines(string(recorded)) {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Fatalf("malformed line in %s: %q", sums, line)
		}
		want[fields[1]] = fields[0]
	}
	for _, path := range []string{
		"../../proto/agent/v1/agent.proto", "../../proto/Dockerfile", "agent.pb.go", "agent_grpc.pb.go",
	} {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(b)
		if got := hex.EncodeToString(sum[:]); got != want[filepath.Base(path)] {
			t.Errorf("%s changed since the code was generated (hash %s, recorded %q); run proto/generate.sh and commit the results",
				path, got, want[filepath.Base(path)])
		}
	}
}
