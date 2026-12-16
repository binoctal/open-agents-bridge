package delegation

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// Round-problem vocabulary freshness (v0.13.84, fourth three-end contract):
// the Problem* constants in this package must equal, in declaration order, the
// problemKinds the contracts artifact pins. A kind renamed or added without
// `make export-contracts` (and updating DELEGATION_PROBLEM_KINDS in
// packages/contracts/src/index.ts) fails here AND in the web contracts test
// (apps/web/src/test/contracts-reconciliation.test.ts). The artifact lives in
// the parent repository, reachable only when the submodule is checked out in
// its usual place — skip silently when absent, like the sibling
// internal/bridge/contract_export_test.go.
func TestProblemKindsArtifactInSync(t *testing.T) {
	const artifact = "../../../packages/contracts/bridge-message-types.json"
	raw, err := os.ReadFile(artifact)
	if err != nil {
		if os.IsNotExist(err) {
			t.Skip("contracts artifact not present (standalone bridge checkout)")
		}
		t.Fatalf("read %s: %v", artifact, err)
	}
	var pinned struct {
		ProblemKinds []string `json:"problemKinds"`
	}
	if err := json.Unmarshal(raw, &pinned); err != nil {
		t.Fatalf("parse %s: %v", artifact, err)
	}
	live, err := ExtractProblemKinds(".")
	if err != nil {
		t.Fatalf("extract live problem kinds: %v", err)
	}
	if len(live) == 0 {
		// Same guard as the dispatch/status extractors: a walk that stopped
		// matching would empty the vocabulary without any parse error.
		t.Fatalf("no problem kinds found — extractor broken?")
	}
	if !reflect.DeepEqual(live, pinned.ProblemKinds) {
		t.Fatalf("problem-kind vocabulary drifted: live %v vs pinned %v — run `make export-contracts` and update DELEGATION_PROBLEM_KINDS in packages/contracts/src/index.ts", live, pinned.ProblemKinds)
	}
}
