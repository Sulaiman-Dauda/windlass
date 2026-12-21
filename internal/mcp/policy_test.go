package mcp

import (
	"strings"
	"testing"
)

// get_project carries the policy check's findings, scrubbed like the rest
// of its free text, and a project whose check cannot run still answers.
func TestGetProjectIncludesPolicyFindings(t *testing.T) {
	api := deployFake()
	s := newTestServer(t, api)
	out, text, isError := callTool(t, s, "get_project", map[string]any{"project": "web"})
	if isError {
		t.Fatalf("get_project failed: %s", text)
	}
	findings, _ := out["policy_findings"].([]any)
	if len(findings) != 1 {
		t.Fatalf("policy_findings = %v, want one finding: %s", out["policy_findings"], text)
	}
	f, _ := findings[0].(map[string]any)
	if f["key"] != "privileged:app" || f["level"] != "warning" {
		t.Errorf("finding = %v", f)
	}
	if strings.Contains(text, plantedSecret) {
		t.Errorf("get_project leaked an env value: %s", text)
	}
	// What the check could not read comes too, or an empty list would
	// read as a clean project.
	notes, _ := out["policy_notes"].([]any)
	if len(notes) != 1 || !strings.HasPrefix(notes[0].(string), "big.yaml is over 1 MiB") {
		t.Errorf("policy_notes = %v", out["policy_notes"])
	}

	api.policyDown = true
	out, text, isError = callTool(t, s, "get_project", map[string]any{"project": "web"})
	if isError {
		t.Fatalf("get_project on a project without a policy answer failed: %s", text)
	}
	if _, ok := out["policy_findings"]; ok {
		t.Errorf("policy_findings present though the check did not run: %s", text)
	}
	if note, _ := out["policy_note"].(string); !strings.Contains(note, "did not run") {
		t.Errorf("policy_note = %q", note)
	}
}
