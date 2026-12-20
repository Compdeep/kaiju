package memory

import (
	"fmt"
	"strings"
	"testing"
)

// The two shapes, taken from real stored traces.
//
// An agent run carries tool nodes naming what ran; a chat turn carries a chat node
// and no tools. These are the traces of two consecutive messages in one live
// session: the second answered "Confirmed in source and generated outputs" about
// the files the first had written.
func TestProvenanceOfTellsAnAgentRunFromAChatTurn(t *testing.T) {
	agentRun := `[
	  {"id":"n0","type":"preflight","state":"done","tag":"reading the request"},
	  {"id":"n1","type":"executive","state":"done","tag":"plan"},
	  {"id":"n2","type":"tool","state":"done","tag":"read_sections_py","tool":"file_read"},
	  {"id":"n3","type":"tool","state":"done","tag":"edit_architecture_intro","tool":"edit_file"},
	  {"id":"n4","type":"tool","state":"done","tag":"rebuild_docs","tool":"bash"},
	  {"id":"n5","type":"tool","state":"done","tag":"verify_intro_update","tool":"bash"},
	  {"id":"n6","type":"reflection","state":"done","tag":"reflect"}
	]`
	if got := Provenance(agentRun); got != "file_read: done; edit_file: done; bash: done ×2" {
		t.Errorf("Provenance(agent run) = %q, want each step in order, repeats folded", got)
	}

	chatTurn := `[
	  {"id":"n0","type":"preflight","state":"done","tag":"reading the request"},
	  {"id":"n1","type":"chat","state":"done","tag":"chat"}
	]`
	if got := Provenance(chatTurn); got != "" {
		t.Errorf("Provenance(chat turn) = %q, want empty: it ran nothing", got)
	}
}

// Absence is not a claim.
//
// Most stored history predates tracing, and a chat-lane, vision or CLI reply never
// writes one, so "" has to mean "nothing is known" everywhere it is read. Reporting
// it as "ran nothing" would describe three quarters of the record as fabricated.
func TestProvenanceOfSaysNothingWhenNothingIsKnown(t *testing.T) {
	for name, trace := range map[string]string{
		"no trace":    "",
		"whitespace":  "   \n",
		"not json":    "{broken",
		"wrong shape": `{"nodes":[]}`,
		"empty array": "[]",
	} {
		if got := Provenance(trace); got != "" {
			t.Errorf("Provenance(%s) = %q, want empty", name, got)
		}
	}
}

// compute is the coder: it writes files, so it is work even though what it ran is
// not a named tool.
func TestProvenanceOfCountsCompute(t *testing.T) {
	trace := `[{"id":"n0","type":"compute","state":"done","tag":"write_the_patch"}]`
	if got := Provenance(trace); got != "compute: done" {
		t.Errorf("Provenance(compute) = %q, want compute", got)
	}
}

// What each step did, in the shapes the trace stores them (chat 554d9311,
// 2026-12-20): the file an edit wrote, a command's exit code, why a step
// failed. A skipped step never ran and is left out.
func TestProvenanceOfSaysWhatEachStepDid(t *testing.T) {
	trace := `[
	  {"id":"n0","type":"executive","state":"resolved"},
	  {"id":"n1","type":"tool","tool":"edit_file","state":"resolved","payload":{"code_path":"/w/project/s/ces_sender.py"}},
	  {"id":"n2","type":"tool","tool":"bash","state":"resolved","payload":{"exit_code":0}},
	  {"id":"n3","type":"tool","tool":"edit_file","state":"failed","err":"coder blocked: the test file was not supplied"},
	  {"id":"n4","type":"tool","tool":"file_write","state":"resolved","payload":{"path":"/w/project/s/t.json"}},
	  {"id":"n5","type":"tool","tool":"bash","state":"skipped","err":"skipped: needs n3"}
	]`
	want := "edit_file ces_sender.py: done; bash: exit 0; edit_file: failed (coder blocked: the test file was not supplied); file_write t.json: done"
	if got := Provenance(trace); got != want {
		t.Errorf("Provenance =\n %q\nwant\n %q", got, want)
	}
}

// A planned turn with no steps did run: it ran nothing, and says so. A chat
// turn says nothing (see above).
func TestProvenanceOfAPlannedAnswer(t *testing.T) {
	trace := `[{"id":"n0","type":"preflight","state":"resolved"},{"id":"n1","type":"executive","state":"resolved"}]`
	if got := Provenance(trace); got != "no tools ran" {
		t.Errorf("Provenance(planned answer) = %q, want \"no tools ran\"", got)
	}
}

// A long run keeps its last steps, so its latest failure is not the one cut.
func TestALongRunKeepsItsLastSteps(t *testing.T) {
	var nodes []string
	for i := 0; i < 15; i++ {
		nodes = append(nodes, fmt.Sprintf(`{"type":"tool","tool":"t%d","state":"resolved"}`, i))
	}
	nodes = append(nodes, `{"type":"tool","tool":"bash","state":"failed","err":"boom"}`)
	got := Provenance("[" + strings.Join(nodes, ",") + "]")
	if !strings.HasPrefix(got, "4 earlier steps not shown; ") || !strings.HasSuffix(got, "bash: failed (boom)") {
		t.Errorf("the last steps were not kept: %s", got)
	}
}
