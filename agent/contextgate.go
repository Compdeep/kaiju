package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/Compdeep/kaiju/agent/toolapi"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Compdeep/kaiju/agent/llm"
	"github.com/Compdeep/kaiju/agent/prompt"
)

// ContextGate is the SINGLETON context API for an investigation. There is
// exactly ONE ContextGate per Graph, constructed in setupDAGPipeline and
// reachable as graph.Context. It dies with the graph at investigation end.
//
// It is the SINGLE ENTRY POINT for prompt context retrieval. Every LLM-calling
// node in the agent funnels its context loading through Get() so there is one
// place to inspect, gate, audit, and evolve what gets injected into prompts.
// No code outside ContextGate should read worklog/blueprint/workspace state
// directly — always go through graph.Context.Get().
//
// The gate owns:
//   - The catalog of context sources (10 built-in: blueprint, worklog,
//     node_returns, workspace_tree, service_state, history, skill_guidance,
//     workspace_deep, function_map, existing_blueprints).
//   - The optional LLM-driven curator that runs when a request includes a
//     Query string.
//   - Per-call logging and (with KAIJU_PROMPT_DEBUG=1) on-disk dumps.
//
// What the gate DOES NOT own (intentional architectural boundaries):
//   - Memory. Conversational memory (semantic / episodic / procedural facts
//     about the user) lives at the chat boundary in api.go and is managed by
//     memory.Manager. It is injected into Trigger.History on the way in and
//     persisted on the way out. The execution layer (this file, the sources,
//     and every graph node) MUST NOT query or write memory. This is a
//     security boundary against prompt-injection attacks: a malicious tool
//     output cannot cause memory writes if memory is unreachable from
//     execution-layer code.
//   - Tool-facing memory (memory_store / memory_recall / memory_search) is a
//     separate path: those tools let the LLM EXPLICITLY decide to read or
//     write memory as a deliberate action, just like file_write or bash.
//     That is allowed because it requires LLM intent, not automatic injection.
//
// Concurrency: the source registry is built once at construction and read-only
// thereafter. Get() is safe to call from multiple goroutines. The curator mutex
// serializes the (rare) LLM call so we don't fire two curators in parallel for
// the same gate.
type ContextGate struct {
	graph   *Graph
	trigger *Trigger
	agent   *Agent
	sources map[string]ContextSource
	mu      sync.Mutex // serializes curator calls (cheap, infrequent)
}

// ContextRequest declares what a caller needs.
//
// If Query is non-empty, the curator LLM runs over QuerySources and produces
// a Summary. Otherwise the curator is skipped and Summary is empty.
//
// ReturnSources are loaded in declaration order — earlier entries are higher
// priority. When the cumulative size exceeds MaxBudget the gate trims, never
// errors:
//   - Sources that fully fit are kept verbatim.
//   - The boundary source (the one that overflows) is head-truncated to fit
//     the remaining budget if at least 500 chars remain, otherwise dropped.
//   - All later sources are dropped.
//
// The gate logs a warning whenever it trims so silent context collapse is
// observable. The response is still returned successfully so callers always
// have something to work with.
type ContextRequest struct {
	Query         string       // optional intent string. If set, curator runs.
	QuerySources  []SourceSpec // sources the curator reads to build the summary
	ReturnSources []SourceSpec // sources returned verbatim, ordered by priority (first = most important)
	MaxBudget     int          // total char budget. 0 = use default (32000).

	// OmitCurrentTime leaves out the "Current time:" line the gate otherwise
	// puts at the top of the first source.
	//
	// That line is there so a model reading gathered data can tell how old it
	// is. A request whose sources hold no timestamps has nothing to compare
	// against, and a caller that already made one gate call would otherwise
	// carry the line twice.
	OmitCurrentTime bool
}

// SourceSpec selects one source by name with optional parameters. The Params
// shape depends on the source — see helper constructors below.
type SourceSpec struct {
	Name      string
	Params    map[string]any
	TailTrunc bool // when true, truncation keeps the END of the content (newest entries) instead of the beginning
	Weight    int  // relative share in fairShareAllocate (default 1). Higher = more of the shared budget — e.g. node results (the payload: URLs + evidence) outrank the worklog.
}

// ContextResponse is what callers receive from Get().
type ContextResponse struct {
	Summary string            // curator output. Empty if Query was empty.
	Sources map[string]string // verbatim ReturnSources keyed by source name.
	// Trimmed lists source names that were truncated or dropped to fit the
	// budget. Empty when everything fit. Callers can log this to surface
	// silent context degradation.
	Trimmed []string
}

// ContextSource is implemented by each registered source. It produces a string
// of context content given the current graph, trigger, agent, and source-specific
// params. Sources should not panic on missing or malformed params — return
// empty string instead.
type ContextSource interface {
	Name() string
	Load(g *Graph, t *Trigger, a *Agent, params map[string]any) (string, error)
}

// ── Construction ────────────────────────────────────────────────────────────

// NewContextGate constructs a gate bound to a specific investigation. The gate
// is registered into the Graph immediately so subsequent code can find it via
// graph.Context.
func NewContextGate(graph *Graph, trigger *Trigger, agent *Agent) *ContextGate {
	g := &ContextGate{
		graph:   graph,
		trigger: trigger,
		agent:   agent,
		sources: make(map[string]ContextSource),
	}
	g.registerDefaultSources()
	return g
}

// registerDefaultSources installs the built-in context sources. Each is
// stateless — only the registry holds them.
//
// IMPORTANT: there is intentionally no memory source. See the constants block
// below and the architectural doc at the top of this file. Memory is a
// conversation-boundary concern, not an execution-layer concern.
func (g *ContextGate) registerDefaultSources() {
	g.sources[SourceBlueprint] = &blueprintSource{}
	g.sources[SourceWorklog] = &worklogSource{}
	g.sources[SourceNodeReturns] = &nodeReturnsSource{}
	g.sources[SourceWorkspaceTree] = &workspaceTreeSource{}
	g.sources[SourceServiceState] = &serviceStateSource{}
	g.sources[SourceHistory] = &historySource{}
	g.sources[SourceSkillGuidance] = &skillGuidanceSource{}
	g.sources[SourceWorkspaceDeep] = &workspaceDeepSource{}
	g.sources[SourceFunctionMap] = &functionMapSource{}
	g.sources[SourceExistingBlueprints] = &existingBlueprintsSource{}
	g.sources[SourceToolIndex] = &toolIndexSource{}
	g.sources[SourceStepOutcomes] = &stepOutcomesSource{}
}

// Source name constants. Use these in SourceSpec rather than string literals
// so a typo is a compile error, not a silent miss.
//
// IMPORTANT: there is no "memory" source by design. Memory is conversational
// state that lives at the chat boundary (api.go input → trigger.History →
// aggregator output → memory.Manager.StoreMessage). The execution layer
// (ContextGate, sources, graph nodes) MUST NOT touch memory. See the
// architectural doc block at the top of this file for the reasoning.
const (
	SourceBlueprint          = "blueprint"
	SourceWorklog            = "worklog"
	SourceNodeReturns        = "node_returns"
	SourceWorkspaceTree      = "workspace_tree"
	SourceServiceState       = "service_state"
	SourceHistory            = "history"
	SourceSkillGuidance      = "skill_guidance"
	SourceWorkspaceDeep      = "workspace_deep"
	SourceFunctionMap        = "function_map"
	SourceExistingBlueprints = "existing_blueprints"
	SourceToolIndex          = "tool_index"
	SourceStepOutcomes       = "step_outcomes"
)

// ── Per-source filter / focus convention ────────────────────────────────────
//
// Each source defines its OWN param names for filtering and focus. There is
// NO shared "Focus" field — different data shapes need different narrowing
// vocabularies, and forcing uniformity hides what each source actually
// supports. Instead, every supported param is exposed via a typed helper
// constructor that documents the intent at the call site.
//
// To learn what a source supports, look at its helper constructors below
// (e.g. Blueprint, BlueprintNamed, BlueprintSection, BlueprintSections).
// New filters always come with a new constructor — do NOT add hidden params
// only readable from string literals.
//
// Currently supported per-source filters:
//
//   blueprint:
//     - name (string)            see BlueprintNamed("path/to/file.md")
//     - section (string)         see BlueprintSection("Files")
//     - sections ([]string)      see BlueprintSections("Goal", "Build System")
//
//   worklog:
//     - lines (int)              see Worklog(20, "all")
//     - filter (string)          one of "all" | "failures" | "successes"
//
//   node_returns:
//     - filter (string)          one of "all" | "failures"
//     - types ([]string)         narrow by tool name (e.g. ["bash","compute"])
//
//   workspace_tree:
//     - max_depth (int)
//     - focus_dir (string)       restrict scan to a subdirectory
//
//   workspace_deep:
//     - max_depth (int)
//
//   service_state:
//     - status (string)          one of "running" | "crashed" | ""
//     - names ([]string)         narrow to specific services
//
//   history:
//     - turns (int)              last N conversation turns
//
//   skill_guidance:
//     - topics ([]string)        e.g. ["Coder", "Debug", "Architect"]
//
//   function_map:
//     - max_depth (int)
//     - max_bytes (int)
//
//   existing_blueprints:
//     (no params yet — returns all blueprints in the session subdir)
//
// When adding a new filter:
//   1. Add the param to the source's Load() method, reading via paramString /
//      paramInt / paramStringSlice.
//   2. Add a typed helper constructor next to the existing constructors for
//      that source.
//   3. Add a one-line entry to this list.
//   4. Add a unit test in contextgate_test.go.
//   5. If the parsing logic is reusable (e.g. markdown sections), put the
//      parser in textutil.go, NOT a new file.

// ── Get: the API ────────────────────────────────────────────────────────────

const (
	defaultMaxBudget = 32000
	// gateTruncMarker is appended to a source that was head-truncated by the
	// gate's priority-trim logic. Distinct from per-source truncation markers
	// so callers can tell where the cut happened.
	gateTruncMarker = "\n\n...(truncated by contextgate to fit budget)\n"
	// gateMinChunk is the minimum number of chars left over for a boundary
	// source to be worth truncating. Below this we drop instead of truncate.
	gateMinChunk = 500
)

// loadedSource pairs a SourceSpec with its loaded content and index position.
type loadedSource struct {
	spec    SourceSpec
	content string
	idx     int // original position in ReturnSources
}

// fairShareAllocate distributes a character budget across loaded sources.
// Each source gets an equal share of the remaining budget. Sources smaller
// than their share leave surplus for the rest. Sources larger than their
// share are truncated to fit. Returns the allocated content per source
// (same order as input) and the names of any truncated sources.
//
// Truncation direction is per-source: TailTrunc keeps the end (newest),
// default keeps the beginning (highest priority content at the top).
func fairShareAllocate(sources []loadedSource, budget int) ([]string, []string) {
	n := len(sources)
	if n == 0 {
		return nil, nil
	}

	allocated := make([]string, n)
	settled := make([]bool, n)
	weight := make([]int, n)
	var trimmed []string

	// Weighted shares: a source with Weight w gets w/ΣW of the remaining budget.
	// Default weight is 1 (equal fair-share, the old behaviour); node results run
	// at 3 so the worklog can't halve the URLs + evidence the next frame needs.
	remaining := budget
	unsettledW := 0
	for i, s := range sources {
		w := s.spec.Weight
		if w <= 0 {
			w = 1
		}
		weight[i] = w
		if s.content == "" {
			settled[i] = true // nothing to allocate
		} else {
			unsettledW += w
		}
	}
	shareOf := func(i int) int {
		if unsettledW <= 0 {
			return 0
		}
		return remaining * weight[i] / unsettledW
	}

	// Iterate until all sources are settled. Each pass settles at least one source
	// (any that fits its weighted share, returning surplus), so it converges.
	for {
		progress := false
		anyUnsettled := false
		for i, s := range sources {
			if settled[i] {
				continue
			}
			if len(s.content) <= shareOf(i) {
				// Fits within its share — settle it, surplus goes back to the pool.
				allocated[i] = s.content
				remaining -= len(s.content)
				unsettledW -= weight[i]
				settled[i] = true
				progress = true
			} else {
				anyUnsettled = true
			}
		}
		if !anyUnsettled {
			break
		}
		if !progress {
			// No remaining source fit its share this pass. Truncate each to its
			// weighted share (proportional split of the remaining budget).
			for i, s := range sources {
				if settled[i] {
					continue
				}
				share := shareOf(i)
				if share < gateMinChunk {
					// Not worth truncating — drop entirely.
					allocated[i] = ""
				} else {
					cut := share - len(gateTruncMarker)
					if cut < 0 {
						cut = 0
					}
					if s.spec.TailTrunc {
						// Keep the end (newest entries).
						allocated[i] = gateTruncMarker + s.content[len(s.content)-cut:]
					} else {
						// Keep the beginning (default).
						allocated[i] = s.content[:cut] + gateTruncMarker
					}
				}
				trimmed = append(trimmed, s.spec.Name)
				settled[i] = true
			}
			break
		}
	}

	return allocated, trimmed
}

// Get loads the requested context. This is the only public entry point.
//
// Path 1 (no Query): loads ReturnSources, returns them verbatim. No LLM call.
// Path 2 (with Query): loads QuerySources, calls the curator LLM to produce
// a relevant summary, then loads ReturnSources verbatim. One LLM call.
//
// Errors:
//   - If a requested source name is unknown: returns error.
//   - If the curator LLM fails: returns the deterministic ReturnSources with an
//     empty Summary and logs the failure (fail-open, not fail-closed).
//
// Budget overflow is NOT an error. ReturnSources are loaded in declaration
// order; if cumulative size exceeds MaxBudget the gate trims the boundary
// source to fit (when at least gateMinChunk chars remain) and drops later
// sources entirely. The trimmed source names appear in resp.Trimmed and a
// warning is logged. This avoids the failure mode where a slightly oversized
// request returns NOTHING and the caller silently runs blind.
func (g *ContextGate) Get(ctx context.Context, req ContextRequest) (*ContextResponse, error) {
	if g == nil {
		return nil, fmt.Errorf("contextgate: nil gate")
	}
	if req.MaxBudget <= 0 {
		req.MaxBudget = defaultMaxBudget
	}
	// Callers name a budget that expresses how much this stage needs relative to
	// the others. What it can't express is the model, so the scale comes from
	// there. Unchanged when the window is unknown. See contextbudget.go.
	req.MaxBudget = g.agent.scaleBudget(req.MaxBudget)

	// Coding context on a run that writes no code is cost without benefit: the
	// blueprint and the workspace listings are assembled, truncated against the
	// budget, and then crowd out evidence that was actually gathered. Dropped
	// here rather than in every caller's recipe, so a recipe that still lists
	// them is simply right about what it wants and wrong about this run.
	if g.graph != nil && !g.graph.HasComputeWork() {
		rs, d1 := dropCodingSources(req.ReturnSources)
		qs, d2 := dropCodingSources(req.QuerySources)
		req.ReturnSources, req.QuerySources = rs, qs
		if len(d1)+len(d2) > 0 {
			log.Printf("[ctx] gate: dropped coding source(s) on a non-compute run: %v", append(d1, d2...))
		}
	}

	start := time.Now()
	resp := &ContextResponse{Sources: make(map[string]string)}

	// 1. Load all ReturnSources, then fair-share allocate the budget.
	//    Each source gets an equal share; sources smaller than their share
	//    leave surplus for the rest. This prevents a single large source
	//    from starving later sources. TailTrunc sources (e.g. worklog) keep
	//    their newest entries when truncated.
	var loaded []loadedSource
	for i, spec := range req.ReturnSources {
		content, err := g.loadSource(spec)
		if err != nil {
			return nil, fmt.Errorf("contextgate: load %q: %w", spec.Name, err)
		}
		loaded = append(loaded, loadedSource{spec: spec, content: content, idx: i})
	}

	allocated, trimmedNames := fairShareAllocate(loaded, req.MaxBudget)
	used := 0
	for i, ls := range loaded {
		resp.Sources[ls.spec.Name] = allocated[i]
		used += len(allocated[i])
	}
	resp.Trimmed = trimmedNames

	// "Current time:" goes into any source but the tool index.
	//
	// It is the one line here that differs on every call, and a provider reuses
	// its work on a prompt only as far as the first character that differs from
	// the one before. The tool index is the largest block any stage sends —
	// 39,564 characters of a 61,399-character planner prompt, measured — and it
	// does not change between calls. Leading it with a clock put the break at
	// character 17,242, so the index and everything below it was re-read, and
	// charged for, every time: 28% of that prompt could cache.
	//
	// Any other returned source will do, and the ones there are — a worklog, a
	// workspace tree — change anyway, so a clock in front of them costs nothing
	// that was not already lost. The index is the only one worth protecting.
	//
	// It still goes there when nothing else is returned: a stage that asked for
	// the index alone would otherwise be told the date by nobody, and a model
	// guessing at "now" writes a plausible wrong date into a parameter.
	if !req.OmitCurrentTime {
		tsLine := "Current time: " + time.Now().UTC().Format(llmTimeFormat) + "\n\n"
		target := ""
		for _, spec := range req.ReturnSources {
			if resp.Sources[spec.Name] == "" {
				continue
			}
			if target == "" {
				target = spec.Name // the fallback: first non-empty, whatever it is
			}
			if spec.Name != SourceToolIndex {
				target = spec.Name
				break
			}
		}
		if target != "" {
			resp.Sources[target] = tsLine + resp.Sources[target]
		}
	}

	if len(resp.Trimmed) > 0 {
		log.Printf("[ctx] gate: budget %d, fair-share trimmed/dropped %v (used %d of %d)",
			req.MaxBudget, resp.Trimmed, used, req.MaxBudget)
	}

	// returnTotal is the post-trim total. The curator gets the leftover budget.
	returnTotal := used

	// 2. If no Query, we're done.
	if req.Query == "" {
		g.logGet(req, resp, false, time.Since(start))
		return resp, nil
	}

	// 3. Load QuerySources for the curator.
	queryInputs := make(map[string]string)
	for _, spec := range req.QuerySources {
		content, err := g.loadSource(spec)
		if err != nil {
			log.Printf("[ctx] curator: failed to load query source %q: %v", spec.Name, err)
			continue
		}
		if content != "" {
			queryInputs[spec.Name] = content
		}
	}

	// 4. Calculate remaining budget for the curator output, then proportionally
	//    truncate query inputs if their total exceeds ~4x the remaining budget
	//    (rough rule of thumb: input ~ 4x output).
	remaining := req.MaxBudget - returnTotal
	if remaining < 1000 {
		// Not enough room for a meaningful summary. Skip curator gracefully.
		log.Printf("[ctx] curator: skipping (only %d chars remaining after returns)", remaining)
		g.logGet(req, resp, false, time.Since(start))
		return resp, nil
	}
	if len(queryInputs) > 0 {
		queryInputs = proportionalTruncate(queryInputs, remaining*4)
	}

	// 5. Run the curator. Failure is fail-open: log, return without summary.
	summary, err := g.runCurator(ctx, req.Query, queryInputs, remaining)
	if err != nil {
		log.Printf("[ctx] curator failed: %v (returning raw sources)", err)
		g.logGet(req, resp, false, time.Since(start))
		return resp, nil
	}
	resp.Summary = summary
	g.logGet(req, resp, true, time.Since(start))
	return resp, nil
}

// loadSource resolves a SourceSpec against the registry and invokes the source.
// Unknown source names are an error.
func (g *ContextGate) loadSource(spec SourceSpec) (string, error) {
	if spec.Name == "" {
		return "", fmt.Errorf("source name is empty")
	}
	src, ok := g.sources[spec.Name]
	if !ok {
		return "", fmt.Errorf("unknown source %q", spec.Name)
	}
	return src.Load(g.graph, g.trigger, g.agent, spec.Params)
}

// proportionalTruncate scales each entry down so the total fits within the
// target. Falls back to head-truncation per source. Deterministic and cheap.
func proportionalTruncate(inputs map[string]string, target int) map[string]string {
	total := 0
	for _, s := range inputs {
		total += len(s)
	}
	if total <= target || total == 0 {
		return inputs
	}
	factor := float64(target) / float64(total)
	out := make(map[string]string, len(inputs))
	for name, content := range inputs {
		newLen := int(float64(len(content)) * factor)
		if newLen >= len(content) {
			out[name] = content
			continue
		}
		if newLen < 200 {
			// Don't truncate to nothing — keep at least 200 chars or drop.
			if len(content) > 200 {
				out[name] = content[:200] + "\n...(truncated)"
			} else {
				out[name] = content
			}
			continue
		}
		out[name] = content[:newLen] + "\n...(truncated)"
	}
	return out
}

// logGet emits a one-line summary of every Get() call for observability.
func (g *ContextGate) logGet(req ContextRequest, resp *ContextResponse, curatorRan bool, dur time.Duration) {
	querySrcs := make([]string, 0, len(req.QuerySources))
	for _, s := range req.QuerySources {
		querySrcs = append(querySrcs, s.Name)
	}
	returnSrcs := make([]string, 0, len(req.ReturnSources))
	for _, s := range req.ReturnSources {
		returnSrcs = append(returnSrcs, s.Name)
	}
	returnSize := 0
	for _, c := range resp.Sources {
		returnSize += len(c)
	}
	log.Printf("[ctx] gate.Get query=%q query_sources=%v return_sources=%v budget=%d return_size=%d summary_size=%d curator=%v took=%s",
		Text.TruncateLog(req.Query, 60), querySrcs, returnSrcs,
		req.MaxBudget, returnSize, len(resp.Summary), curatorRan, dur)
	// Note: per-call dumps are now captured by WriteLLMTrace in each LLM
	// caller, which includes the gate's response inline. See debuglog.go.
}

// ── Curator ─────────────────────────────────────────────────────────────────

// curatorSystemPrompt moved to prompt.Curator
// (internal/agent/prompt/prompts.md).

// runCurator builds the user message and calls the executor LLM. Returns the
// extracted summary string. Failures bubble up; the caller decides how to react.
func (g *ContextGate) runCurator(ctx context.Context, query string, sources map[string]string, budget int) (string, error) {
	if g.agent == nil || g.agent.executor == nil {
		return "", fmt.Errorf("no executor LLM client available")
	}
	if len(sources) == 0 {
		return "", nil // nothing to curate
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	// Build user message
	var sb strings.Builder
	sb.WriteString("QUERY:\n")
	sb.WriteString(query)
	sb.WriteString("\n\n")
	sb.WriteString(fmt.Sprintf("SIZE BUDGET: %d characters\n\n", budget))
	sb.WriteString("SOURCES:\n\n")
	// Sort source names for deterministic output
	names := make([]string, 0, len(sources))
	for name := range sources {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		sb.WriteString(fmt.Sprintf("[%s]\n", name))
		sb.WriteString(sources[name])
		sb.WriteString("\n\n")
	}

	resp, err := g.agent.completeLightChecked(ctx, &llm.ChatRequest{
		Messages: []llm.Message{
			{Role: "system", Content: prompt.Curator},
			{Role: "user", Content: sb.String()},
		},
		Tools:       []llm.ToolDef{curatorSchema()},
		ToolChoice:  "required",
		Temperature: 0.0,
		MaxTokens:   g.agent.replyBudget(ctx, Light, replyStructuredBudget),
	})
	if err != nil {
		return "", fmt.Errorf("curator LLM: %w", err)
	}

	raw, err := extractToolArgs(resp)
	if err != nil {
		return "", fmt.Errorf("curator: %w", err)
	}
	var parsed struct {
		Summary string `json:"summary"`
	}
	if err := ParseLLMJSON(raw, &parsed); err != nil {
		// Fallback: if extraction failed, use the raw text. Function-calling
		// should make this rare but defense in depth.
		log.Printf("[ctx] curator output not valid JSON, using raw: %v", err)
		return strings.TrimSpace(raw), nil
	}
	return parsed.Summary, nil
}

// ── Source helper constructors ──────────────────────────────────────────────
// These keep call sites clean. Prefer constructors over building SourceSpec
// structs by hand — they enforce the param shape per source.

// Blueprint returns a spec for the latest blueprint on disk.
func Blueprint() SourceSpec {
	return SourceSpec{Name: SourceBlueprint, Params: map[string]any{}}
}

// BlueprintNamed returns a spec for a blueprint by file path or basename.
// Empty name = latest.
func BlueprintNamed(name string) SourceSpec {
	return SourceSpec{Name: SourceBlueprint, Params: map[string]any{"name": name}}
}

// BlueprintSection returns a spec for a single ## section of the latest
// blueprint. The heading is the text after "## " (e.g. "Files", "Build System").
// If the section is missing, the source returns empty.
func BlueprintSection(heading string) SourceSpec {
	return SourceSpec{Name: SourceBlueprint, Params: map[string]any{
		"section": heading,
	}}
}

// BlueprintSections returns a spec for multiple ## sections of the latest
// blueprint, concatenated in the order requested. Missing sections are
// silently dropped. Useful when the caller wants several specific parts of
// the blueprint without the overhead of the whole document.
func BlueprintSections(headings ...string) SourceSpec {
	return SourceSpec{Name: SourceBlueprint, Params: map[string]any{
		"sections": headings,
	}}
}

// Worklog returns a spec for the worklog. filter: "all"|"failures"|"successes".
// TailTrunc is set so budget truncation keeps the newest entries (the end of
// the log), not the oldest.
func Worklog(lines int, filter string) SourceSpec {
	return SourceSpec{Name: SourceWorklog, Params: map[string]any{
		"lines":  lines,
		"filter": filter,
	}, TailTrunc: true}
}

// NodeReturns returns a spec for previously-executed node results.
// filter: "all"|"failures".
/*
 * StepOutcomes selects how each step ended, and what the run holds unused.
 * desc: The one thing no other source carries. NodeReturns gives failures and
 *       successes with nothing between them, so a step that ran, returned, and
 *       produced nothing usable reads as a success — a search with no results,
 *       a read of an empty file, a tool that declined to say whether it found
 *       anything. Weight 2: smaller than the evidence and more important than
 *       the timeline, because it is what the evidence does not say.
 * return: the spec.
 */
func StepOutcomes() SourceSpec {
	return SourceSpec{Name: SourceStepOutcomes, Weight: 2}
}

func NodeReturns(filter string) SourceSpec {
	// Weight 3: node results (the real URLs + evidence the next frame plans from)
	// take the lion's share of a shared budget; the worklog is secondary.
	return SourceSpec{Name: SourceNodeReturns, Params: map[string]any{"filter": filter}, Weight: 3}
}

/*
 * NodeReturnsBesideArcs is NodeReturns("all") for a call that is also given
 * every step as a tool message (BuildMessagesWithResults with graph.Arcs).
 * desc: A step whose tool message already holds its output whole is named under
 *       "### Resolved" without the output, so one call does not carry the same
 *       text twice. Any other step, and every failure, is written as before.
 *       A call that is not given the tool messages — the interjection
 *       reflector — uses NodeReturns("all").
 * return: the spec.
 */
func NodeReturnsBesideArcs() SourceSpec {
	return SourceSpec{Name: SourceNodeReturns, Params: map[string]any{
		"filter":      "all",
		"beside_arcs": true,
	}, Weight: 3}
}

// inToolMessage stands in "### Resolved" for an output its tool message holds.
const inToolMessage = "(in this step's tool message)"

// NodeReturnsTyped narrows by node tool name (e.g. ["bash","compute"]).
func NodeReturnsTyped(filter string, types []string) SourceSpec {
	return SourceSpec{Name: SourceNodeReturns, Params: map[string]any{
		"filter": filter,
		"types":  types,
	}, Weight: 3}
}

// WorkspaceTree returns a spec for the workspace file tree at the given depth.
func WorkspaceTree(maxDepth int) SourceSpec {
	return SourceSpec{Name: SourceWorkspaceTree, Params: map[string]any{
		"max_depth": maxDepth,
	}}
}

// WorkspaceTreeFocus narrows the tree scan to a subdirectory.
func WorkspaceTreeFocus(maxDepth int, focusDir string) SourceSpec {
	return SourceSpec{Name: SourceWorkspaceTree, Params: map[string]any{
		"max_depth": maxDepth,
		"focus_dir": focusDir,
	}}
}

// ServiceState returns a spec for all known services.
func ServiceState() SourceSpec {
	return SourceSpec{Name: SourceServiceState, Params: map[string]any{}}
}

// ServiceStateFiltered returns services matching a status. status: "running"|"crashed".
func ServiceStateFiltered(status string) SourceSpec {
	return SourceSpec{Name: SourceServiceState, Params: map[string]any{"status": status}}
}

// History returns a spec for recent conversation turns.
func History(turns int) SourceSpec {
	return SourceSpec{Name: SourceHistory, Params: map[string]any{"turns": turns}}
}

// SkillGuidance returns a spec for active skill guidance, optionally narrowed
// to topics like "Coder", "Architect", "Debug", "Aggregator", "Planning".
func SkillGuidance(topics []string) SourceSpec {
	return SourceSpec{Name: SourceSkillGuidance, Params: map[string]any{"topics": topics}}
}

/*
 * LabelledGuidance asks for one section, laid out the way the stages that write
 * an answer expect it: an authoritative preamble, each entry titled with its key
 * and the label, and "## Core Principles" included alongside the section.
 * desc: The plain SkillGuidance layout is terser and omits the principles. Both
 *       exist because both are in use and the wording of a prompt is not
 *       something to change while moving where it comes from.
 * param: heading - the section to take, such as "## Aggregator Guidance".
 * param: label - what to call it in each entry's title.
 * return: the source to ask the gate for.
 */
func LabelledGuidance(heading, label string) SourceSpec {
	return SourceSpec{Name: SourceSkillGuidance, Params: map[string]any{
		"topics": []string{heading},
		"label":  label,
	}}
}

// WorkspaceDeep returns a spec for the deep workspace scan: file tree plus
// the contents of small files. Architect-only — much heavier than WorkspaceTree.
func WorkspaceDeep(maxDepth int) SourceSpec {
	return SourceSpec{Name: SourceWorkspaceDeep, Params: map[string]any{"max_depth": maxDepth}}
}

// FunctionMapSpec returns a spec for the function declaration map: a list of
// function signatures discovered across the workspace, formatted for prompt
// injection. Architect-only.
func FunctionMapSpec(maxDepth int, maxBytes int) SourceSpec {
	return SourceSpec{Name: SourceFunctionMap, Params: map[string]any{
		"max_depth": maxDepth,
		"max_bytes": maxBytes,
	}}
}

// ExistingBlueprints returns a spec for ALL blueprints in the session's
// blueprints directory (not just the latest). Architect uses this to build
// on previous work within the same session.
func ExistingBlueprints() SourceSpec {
	return SourceSpec{Name: SourceExistingBlueprints, Params: map[string]any{}}
}

// ToolIndex returns a spec for a compact listing of the tools named in
// `names`. Each entry has the tool signature, description, and (when the
// tool declares one) a compact view of its output schema so the planner
// knows what fields downstream ${step.N.field} placeholders can target.
//
// Pass the relevance-filtered list of tool names the caller wants visible.
// Empty list → no content.
func ToolIndex(names []string) SourceSpec {
	return SourceSpec{Name: SourceToolIndex, Params: map[string]any{"names": names}}
}

// Sources is a tiny convenience to build a slice in call sites:
//
//	gate.Get(req, Sources(Blueprint(), Worklog(20, "all")))
func Sources(specs ...SourceSpec) []SourceSpec {
	return specs
}

// ── Param helpers ───────────────────────────────────────────────────────────

func paramString(p map[string]any, key, def string) string {
	if p == nil {
		return def
	}
	if v, ok := p[key].(string); ok {
		return v
	}
	return def
}

func paramInt(p map[string]any, key string, def int) int {
	if p == nil {
		return def
	}
	switch v := p[key].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	}
	return def
}

func paramStringSlice(p map[string]any, key string) []string {
	if p == nil {
		return nil
	}
	switch v := p[key].(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, x := range v {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// ── Source implementations ──────────────────────────────────────────────────

// blueprintSource: latest blueprint or named.
type blueprintSource struct{}

func (s *blueprintSource) Name() string { return SourceBlueprint }

func (s *blueprintSource) Load(g *Graph, t *Trigger, a *Agent, params map[string]any) (string, error) {
	if a == nil || a.cfg.MetadataDir == "" {
		return "", nil
	}
	sid := ""
	if t != nil {
		sid = t.SessionID
	}

	content := s.loadContent(a, sid, paramString(params, "name", ""))
	if content == "" {
		return "", nil
	}

	// Optional focus: extract one or more named sections (## Heading).
	// Single section via "section" param; multiple via "sections" string slice.
	// Sections are returned in the order requested, separated by blank lines.
	if section := paramString(params, "section", ""); section != "" {
		return Text.ExtractSection(content, "## "+section), nil
	}
	if sections := paramStringSlice(params, "sections"); len(sections) > 0 {
		var parts []string
		for _, sec := range sections {
			extracted := Text.ExtractSection(content, "## "+sec)
			if extracted != "" {
				parts = append(parts, "## "+sec+"\n"+extracted)
			}
		}
		return strings.Join(parts, "\n\n"), nil
	}

	return content, nil
}

// loadContent resolves the blueprint name into raw markdown content. Empty
// name → latest blueprint for the session. Absolute path → direct read.
// Relative name → tries session blueprints dir, then metadata dir.
func (s *blueprintSource) loadContent(a *Agent, sid, name string) string {
	if name == "" {
		return loadLatestBlueprint(a.cfg.MetadataDir, sid)
	}
	if filepath.IsAbs(name) {
		data, err := os.ReadFile(name)
		if err != nil {
			return ""
		}
		return string(data)
	}
	candidate := filepath.Join(blueprintsDir(a.cfg.MetadataDir, sid), name)
	if _, err := os.Stat(candidate); err == nil {
		data, _ := os.ReadFile(candidate)
		return string(data)
	}
	candidate2 := filepath.Join(a.cfg.MetadataDir, name)
	if _, err := os.Stat(candidate2); err == nil {
		data, _ := os.ReadFile(candidate2)
		return string(data)
	}
	return ""
}

// worklogSource: last N lines of the worklog.
type worklogSource struct{}

func (s *worklogSource) Name() string { return SourceWorklog }

func (s *worklogSource) Load(g *Graph, t *Trigger, a *Agent, params map[string]any) (string, error) {
	if a == nil || a.cfg.MetadataDir == "" {
		return "", nil
	}
	lines := paramInt(params, "lines", 30)
	if lines <= 0 {
		return "", nil
	}
	sid := ""
	if t != nil {
		sid = t.SessionID
	}
	wl := readWorklog(a.cfg.MetadataDir, sid, lines)
	if wl == "" {
		return "", nil
	}
	filter := paramString(params, "filter", "all")
	if filter == "all" || filter == "" {
		return wl, nil
	}
	// Apply filter line by line. Cheap and good enough for Phase 1.
	var kept []string
	for _, line := range strings.Split(wl, "\n") {
		switch filter {
		case "failures":
			if containsAnyCI(line, "FAIL", "ERROR", "FAILED", "BLIND_RETRY", "ONESHOT", "REPLAN") {
				kept = append(kept, line)
			}
		case "successes":
			if containsAnyCI(line, "RESOLVED", "COMPLETED", "PASS", "CONTINUE") {
				kept = append(kept, line)
			}
		default:
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n"), nil
}

func containsAnyCI(s string, needles ...string) bool {
	upper := strings.ToUpper(s)
	for _, n := range needles {
		if strings.Contains(upper, strings.ToUpper(n)) {
			return true
		}
	}
	return false
}

// commandResult is the payload of a command step's result.
type commandResult struct {
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	Command  string `json:"command"`
}

// commandData is the payload of n's result when n ran a command.
func commandData(n *Node) (commandResult, bool) {
	var d commandResult
	tb, ok := n.Body.(toolMessageBody)
	if !ok || tb.Envelope().Type != "command" {
		return d, false
	}
	return d, json.Unmarshal(tb.Envelope().Data, &d) == nil
}

// failedLineChars is how long a failure may be and still be written beside
// its tool message in full: a short reason costs less than the note that
// points at it.
const failedLineChars = 300

/*
 * failureHead is the first line of a failure's detail, for the "### Failed"
 * line of a call that carries the step's tool message.
 * desc: For a command, the part before its output: the exit status and the
 *       tool's account of it. Otherwise the first line. Cut to failedLineChars.
 * param: detail - extractFailureDetail's text.
 * return: the head.
 */
func failureHead(detail string) string {
	head := detail
	if i := strings.Index(head, " | "); i >= 0 {
		head = head[:i]
	}
	if i := strings.IndexByte(head, '\n'); i >= 0 {
		head = head[:i]
	}
	return Text.TruncateEvidenceTo(strings.TrimSpace(head), failedLineChars)
}

// commandOutput is what a command printed, stderr first, or "".
func commandOutput(d commandResult) string {
	var parts []string
	if s := strings.TrimSpace(d.Stderr); s != "" {
		parts = append(parts, "stderr: "+s)
	}
	if s := strings.TrimSpace(d.Stdout); s != "" {
		parts = append(parts, "stdout: "+s)
	}
	return strings.Join(parts, " | ")
}

/*
 * failedLine is the worklog line of a step that failed for good.
 * desc: For a command, the engine's sentence ("command failed: exit 2" and the
 *       level the step ran at) names no cause, and the worklog is all the
 *       coder and the planner see of it. In a run the cause was "sh: 1: Syntax
 *       error: Unterminated quoted string", the coder was never shown it, and
 *       it blocked asking for the error output. The command's output goes at
 *       the end, because appendWorklog keeps the end of a long error.
 * param: n - the step.
 * param: errMsg - the engine's sentence.
 * return: errMsg, with the command's output after it where there is one.
 */
func failedLine(n *Node, errMsg string) string {
	if d, ok := commandData(n); ok {
		if out := commandOutput(d); out != "" {
			return errMsg + " | " + out
		}
	}
	return errMsg
}

// extractFailureDetail pulls the most useful error detail from a failed node.
// For bash nodes, it digs into the structured JSON to extract stdout/stderr
// instead of showing the raw JSON wrapper. Used by nodeReturnsSource and
// the aggregator's failure summary.
func extractFailureDetail(n *Node) string {
	// Typed bash: read exit status and streams off the command body directly.
	if d, ok := commandData(n); ok {
		// The tool's own account of the failure leads: it holds the cause, or
		// says the cause is not known when the command printed no error. Built
		// from the exit code alone, a command that sent its errors to /dev/null
		// read as "exit 1" and an empty result (run 19:40 2026-11-12).
		head := fmt.Sprintf("exit %d", d.ExitCode)
		if tb, ok := n.Body.(toolMessageBody); ok && strings.HasPrefix(tb.Envelope().Detail, head) {
			head = tb.Envelope().Detail
		}
		if out := commandOutput(d); out != "" {
			return head + " | " + out
		}
		return fmt.Sprintf("%s (command: %s)", head, d.Command)
	}

	// Try to extract from the result (legacy bash errors are returned as result, not Error)
	raw := n.Result
	if raw == "" && n.Error != nil {
		raw = n.Error.Error()
	}
	if raw == "" {
		return "(no error detail)"
	}

	// Try to parse bash structured error
	var bashErr struct {
		BashError bool   `json:"bash_error"`
		Command   string `json:"command"`
		Stdout    string `json:"stdout"`
		Stderr    string `json:"stderr"`
		ExitCode  int    `json:"exit_code"`
	}
	if json.Unmarshal([]byte(raw), &bashErr) == nil && bashErr.BashError {
		var parts []string
		if bashErr.Stderr != "" {
			parts = append(parts, "stderr: "+bashErr.Stderr)
		}
		if bashErr.Stdout != "" {
			parts = append(parts, "stdout: "+bashErr.Stdout)
		}
		if len(parts) > 0 {
			return fmt.Sprintf("exit %d | %s", bashErr.ExitCode, strings.Join(parts, " | "))
		}
		return fmt.Sprintf("exit %d (command: %s)", bashErr.ExitCode, bashErr.Command)
	}

	// Fallback: raw error
	if n.Error != nil {
		return n.Error.Error()
	}
	return raw
}

// nodeReturnsSource: results from previously-executed nodes in the current graph.
type nodeReturnsSource struct{}

func (s *nodeReturnsSource) Name() string { return SourceNodeReturns }

func (s *nodeReturnsSource) Load(g *Graph, t *Trigger, a *Agent, params map[string]any) (string, error) {
	if g == nil {
		return "", nil
	}
	filter := paramString(params, "filter", "all")
	types := paramStringSlice(params, "types")
	typeSet := make(map[string]bool, len(types))
	for _, ty := range types {
		typeSet[ty] = true
	}

	var sb strings.Builder

	switch filter {
	case "failures":
		failed := g.FailedNodes()
		if len(failed) == 0 {
			return "", nil
		}
		sb.WriteString("The following steps FAILED. Address these — either investigate to find a fix, or conclude with an honest outcome.\n\n")
		for _, f := range failed {
			if len(typeSet) > 0 && !typeSet[f.ToolName] {
				continue
			}
			label := f.Tag
			if label == "" {
				label = f.ToolName
			}
			errMsg := Text.TailTruncate(extractFailureDetail(f), 1200)
			sb.WriteString(fmt.Sprintf("- **%s** (%s): %s\n", label, f.ToolName, errMsg))
		}

	default: // "all" — resolved + failed
		// Split by planning round, so what this round produced is not presented
		// alongside what earlier rounds produced as though the two were equally
		// current. A run that replans several times otherwise reads as though
		// every attempt it ever made were still the situation.
		resolved, earlier, resolvedOrder, earlierOrder := g.resolvedResultsByRoundInOrder()
		failed := g.FailedNodes()

		if len(resolved) == 0 && len(earlier) == 0 && len(failed) == 0 {
			return "", nil
		}

		// How much of one result reaches a prompt is the model's business, and
		// the graph that holds it does not know which model will read it.
		budget := a.budget(evidenceBudget)
		// The cut itself is a pure function; what was lost is a fact about this
		// run, so it is noted here where the run is.
		cut := func(s string) string {
			out := Text.TruncateEvidenceTo(s, budget)
			g.recordCut("evidence", len(s), len(out))
			return out
		}

		// Beside the tool messages, a step whose tool message holds its output
		// whole is named without it: the call already carries that text once.
		var nodes map[string]*Node
		if beside, _ := params["beside_arcs"].(bool); beside {
			nodes = g.resolvedResultNodes()
		}
		write := func(label, result string) {
			if n := nodes[label]; n != nil && g.outputInToolMessage(n) {
				sb.WriteString(fmt.Sprintf("**%s:** %s\n\n", label, inToolMessage))
				return
			}
			sb.WriteString(fmt.Sprintf("**%s:**\n%s\n\n", label, cut(result)))
		}

		if len(resolved) > 0 {
			sb.WriteString("### Resolved\n\n")
			for _, label := range resolvedOrder {
				write(label, resolved[label])
			}
		}

		if len(earlier) > 0 {
			sb.WriteString(earlierRoundsSubheading)
			for _, label := range earlierOrder {
				write(label, earlier[label])
			}
		}

		// Steps that worked but whose output was judged not useful: named with
		// the reason and without their output, which is not evidence.
		if rejected := g.NotUsefulNodes(); len(rejected) > 0 {
			sb.WriteString("### Judged not useful\n\n")
			for _, r := range rejected {
				if len(typeSet) > 0 && !typeSet[r.ToolName] {
					continue
				}
				label := r.Tag
				if label == "" {
					label = r.ToolName
				}
				sb.WriteString(fmt.Sprintf("- **%s** (%s): ran, output not used: %s\n", label, r.ToolName, r.NotUseful))
			}
			sb.WriteString("\n")
		}

		if len(failed) > 0 {
			sb.WriteString("### Failed\n\n")
			for _, f := range failed {
				if len(typeSet) > 0 && !typeSet[f.ToolName] {
					continue
				}
				label := f.Tag
				if label == "" {
					label = f.ToolName
				}
				detail := extractFailureDetail(f)
				if beside, _ := params["beside_arcs"].(bool); beside && len(detail) > failedLineChars && g.failureInToolMessage(f) {
					sb.WriteString(fmt.Sprintf("- **%s** (%s): %s %s\n", label, f.ToolName, failureHead(detail), inToolMessage))
					continue
				}
				sb.WriteString(fmt.Sprintf("- **%s** (%s): %s\n", label, f.ToolName, Text.TailTruncate(detail, 1200)))
			}
		}
	}

	return sb.String(), nil
}

// workspaceTreeSource: light scan of files on disk.
type workspaceTreeSource struct{}

func (s *workspaceTreeSource) Name() string { return SourceWorkspaceTree }

func (s *workspaceTreeSource) Load(g *Graph, t *Trigger, a *Agent, params map[string]any) (string, error) {
	if a == nil || a.cfg.Workspace == "" {
		return "", nil
	}
	depth := paramInt(params, "max_depth", 3)
	focus := paramString(params, "focus_dir", "")

	// The run's working directory, not the workspace: on a server the
	// workspace holds every conversation's folder, and a tree of all of them
	// told a stage nothing about its own (see workspace-plan.md).
	root := a.folders(g).Work
	if focus != "" {
		root = a.workPath(g, focus)
	}
	tree := scanWorkspaceTree(root, depth)
	if tree == "" {
		return "", nil
	}
	return "```\n" + tree + "```", nil
}

// serviceStateSource: reads .services.json registry directly.
type serviceStateSource struct{}

func (s *serviceStateSource) Name() string { return SourceServiceState }

func (s *serviceStateSource) Load(g *Graph, t *Trigger, a *Agent, params map[string]any) (string, error) {
	if a == nil || a.cfg.Workspace == "" {
		return "", nil
	}
	path := filepath.Join(a.cfg.Workspace, ".services.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return "", nil // missing file is normal
	}

	// The registry is an array of records — see internal/tools/service.go.
	var records []map[string]any
	if err := json.Unmarshal(data, &records); err != nil {
		return "", nil
	}
	if len(records) == 0 {
		return "", nil
	}

	statusFilter := paramString(params, "status", "")
	nameFilter := paramStringSlice(params, "names")
	nameSet := make(map[string]bool, len(nameFilter))
	for _, n := range nameFilter {
		nameSet[n] = true
	}

	var sb strings.Builder
	sb.WriteString("Known services:\n")
	count := 0
	for _, r := range records {
		name, _ := r["name"].(string)
		status, _ := r["status"].(string)
		if statusFilter != "" && status != statusFilter {
			continue
		}
		if len(nameSet) > 0 && !nameSet[name] {
			continue
		}
		port, _ := r["port"].(float64)
		pid, _ := r["pid"].(float64)
		cmd, _ := r["command"].(string)
		workdir, _ := r["workdir"].(string)
		sb.WriteString(fmt.Sprintf("- **%s** [%s] pid=%d port=%d workdir=%q command=%q\n",
			name, status, int(pid), int(port), workdir, cmd))
		count++
	}
	if count == 0 {
		return "", nil
	}
	return sb.String(), nil
}

// historySource: recent conversation turns from Trigger.History.
type historySource struct{}

func (s *historySource) Name() string { return SourceHistory }

func (s *historySource) Load(g *Graph, t *Trigger, a *Agent, params map[string]any) (string, error) {
	if t == nil || len(t.History) == 0 {
		return "", nil
	}
	turns := paramInt(params, "turns", 5)
	if turns <= 0 {
		return "", nil
	}
	// Take the last N messages.
	start := 0
	if len(t.History) > turns {
		start = len(t.History) - turns
	}
	var sb strings.Builder
	for _, m := range t.History[start:] {
		sb.WriteString(fmt.Sprintf("[%s] %s\n", m.Role, m.Content))
	}
	return sb.String(), nil
}

// (No memorySource — memory is intentionally not exposed via ContextGate.
// See the architectural doc at the top of this file. Memory lives at the
// chat boundary in api.go and memory.Manager, NOT in the execution layer.)

// skillGuidanceSource: extracts named topics from active skill cards.
type skillGuidanceSource struct{}

func (s *skillGuidanceSource) Name() string { return SourceSkillGuidance }

func (s *skillGuidanceSource) Load(g *Graph, t *Trigger, a *Agent, params map[string]any) (string, error) {
	if a == nil || g == nil || len(g.ActiveCards) == 0 {
		return "", nil
	}
	// A label asks for the answer-writing layout, which ComposeGuidance owns —
	// so there is one place that decides what a guidance block looks like.
	if label, _ := params["label"].(string); label != "" {
		topics := paramStringSlice(params, "topics")
		heading := ""
		if len(topics) > 0 {
			heading = topics[0]
		}
		return ComposeGuidance(a.Guidance(g.ActiveCards), heading, label), nil
	}

	topics := paramStringSlice(params, "topics")
	if len(topics) == 0 {
		// Default: just Debug Guidance (the most useful for runtime)
		topics = []string{"Debug Guidance"}
	}

	var parts []string
	for _, key := range g.ActiveCards {
		body, name := a.lookupGuidanceBody(key)
		if body == "" {
			continue
		}
		var topicParts []string
		for _, topic := range topics {
			heading := topic
			if !strings.HasPrefix(heading, "## ") {
				heading = "## " + heading
				if !strings.Contains(heading, "Guidance") {
					heading = heading + " Guidance"
				}
			}
			section := Text.ExtractSection(body, heading)
			if section != "" {
				topicParts = append(topicParts, fmt.Sprintf("#### %s\n%s", strings.TrimPrefix(heading, "## "), section))
			}
		}
		if len(topicParts) > 0 {
			parts = append(parts, fmt.Sprintf("### %s\n%s", name, strings.Join(topicParts, "\n\n")))
		}
	}
	if len(parts) == 0 {
		return "", nil
	}
	return strings.Join(parts, "\n\n"), nil
}

// workspaceDeepSource: file tree + small file contents + function signatures.
// Architect-only — heavy. Wraps scanWorkspaceDeep.
type workspaceDeepSource struct{}

func (s *workspaceDeepSource) Name() string { return SourceWorkspaceDeep }

func (s *workspaceDeepSource) Load(g *Graph, t *Trigger, a *Agent, params map[string]any) (string, error) {
	if a == nil || a.cfg.Workspace == "" {
		return "", nil
	}
	depth := paramInt(params, "max_depth", 4)
	scan := scanWorkspaceDeep(a.cfg.Workspace, depth)
	return scan, nil
}

// functionMapSource: discovered function declarations across the workspace.
// Architect-only.
type functionMapSource struct{}

func (s *functionMapSource) Name() string { return SourceFunctionMap }

func (s *functionMapSource) Load(g *Graph, t *Trigger, a *Agent, params map[string]any) (string, error) {
	if a == nil || a.cfg.Workspace == "" {
		return "", nil
	}
	depth := paramInt(params, "max_depth", 5)
	maxBytes := paramInt(params, "max_bytes", 16000)
	fm := ScanFunctionMap(a.cfg.Workspace, depth)
	return FormatFunctionMapForPrompt(fm, maxBytes), nil
}

// existingBlueprintsSource: ALL blueprints in the session's blueprints
// directory. Architect-only — different from blueprintSource which returns
// only the latest single blueprint.
type existingBlueprintsSource struct{}

func (s *existingBlueprintsSource) Name() string { return SourceExistingBlueprints }

func (s *existingBlueprintsSource) Load(g *Graph, t *Trigger, a *Agent, params map[string]any) (string, error) {
	if a == nil || a.cfg.MetadataDir == "" {
		return "", nil
	}
	sid := ""
	if t != nil {
		sid = t.SessionID
	}
	return scanExistingBlueprints(a.cfg.MetadataDir, sid), nil
}

// toolIndexSource: compact per-tool listing for the planner. Signature +
// description + compact output shape (property names and their descriptions
// when declared). Output schemas are the bit the planner needs to write
// correct ${step.N.field} placeholders against downstream node results.
type toolIndexSource struct{}

func (s *toolIndexSource) Name() string { return SourceToolIndex }

func (s *toolIndexSource) Load(g *Graph, t *Trigger, a *Agent, params map[string]any) (string, error) {
	if a == nil || a.registry == nil {
		return "", nil
	}
	names := paramStringSlice(params, "names")
	if len(names) == 0 {
		return "", nil
	}
	platform := ""
	if t != nil {
		platform = a.targetPlatform(t.Target)
	}
	return compileToolIndexFor(a.registry, names, pickedGroups(g), platform), nil
}

// compactOutputShape renders a tool's OutputSchema as a concise one-line(ish)
// summary for the planner prompt. Returns "" when the schema has no useful
// shape info.
//
// Format: `{prop1: desc, prop2: desc, ...}` optionally preceded by the
// top-level schema description when it's short and load-bearing (e.g.
// web_fetch's "CONSUMES URLs — does NOT produce URLs" warning).
// hasEnvelopeContent reports whether a schema is an envelope declaring content.
func hasEnvelopeContent(schema json.RawMessage) bool {
	var s struct {
		Envelope   bool                       `json:"x-envelope"`
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if json.Unmarshal(schema, &s) != nil || !s.Envelope {
		return false
	}
	_, ok := s.Properties["content"]
	return ok
}

// hasPart reports whether the rendered field list already names a field.
func hasPart(parts []string, name string) bool {
	for _, p := range parts {
		if strings.HasPrefix(p, name+":") || strings.HasPrefix(p, name+" (") || p == name {
			return true
		}
	}
	return false
}

func compactOutputShape(schema json.RawMessage) string {
	// The tool's own fields, and content. Not the rest of the envelope: a planner
	// shown {data, detail, status, type} learns nothing about what this tool
	// returns and cannot write a reference into it.
	//
	// content is the exception, and it was stripped with the framing for a long
	// time. For a tool whose value IS text — a file read, a document extracted,
	// an image described — the payload beside it is only measurements: path,
	// lines_shown, lines_total, truncated. A planner shown those eight fields and
	// not content has no way to know the field holding the file exists, so it
	// writes ${step.tag} for "the whole result" and receives the measurements.
	// That replaced a nine-line document with an invention twice in one day, and
	// the field it needed was one word it had never been shown.
	envelopeHasContent := hasEnvelopeContent(schema)
	schema = toolapi.PayloadSchema(schema)
	if schema == nil {
		return ""
	}
	var s struct {
		Description string `json:"description"`
		Properties  map[string]struct {
			Type        string `json:"type"`
			Description string `json:"description"`
		} `json:"properties"`
	}
	if json.Unmarshal(schema, &s) != nil {
		return ""
	}
	if len(s.Properties) == 0 && s.Description == "" {
		return ""
	}

	// Names only. A ${step.<tag>.<field>} reference needs the name, and a
	// sentence per field was half the tool index. A rule about using a field
	// goes in the tool's own description, which follows the list; what a field
	// means still reaches the step that reads it (upstream_fields.go).
	var parts []string
	for name := range s.Properties {
		parts = append(parts, name)
	}
	// A tool whose payload is only measurements has its text in content, and a
	// planner never shown that name writes ${step.tag} and gets the measurements.
	if envelopeHasContent && !hasPart(parts, "content") {
		parts = append(parts, "content")
	}
	sortStrings(parts)

	var sb strings.Builder
	if len(parts) > 0 {
		sb.WriteString("{")
		sb.WriteString(strings.Join(parts, ", "))
		sb.WriteString("}")
	}
	if s.Description != "" {
		if sb.Len() > 0 {
			sb.WriteString(" — ")
		}
		sb.WriteString(s.Description)
	}
	return sb.String()
}

// codingOnlySources name the context sources that only make sense for a run
// that writes code — the project blueprint and the workspace introspection.
var codingOnlySources = map[string]bool{
	SourceBlueprint:          true,
	SourceWorkspaceTree:      true,
	SourceWorkspaceDeep:      true,
	SourceFunctionMap:        true,
	SourceExistingBlueprints: true,
}

/*
 * dropCodingSources removes the coding-only sources from a recipe.
 * desc: Returns the remaining specs and the names dropped, so the caller can
 *       say what it left out rather than silently assembling less than asked.
 * param: specs - the requested sources.
 * return: the specs to assemble, and the names removed.
 */
func dropCodingSources(specs []SourceSpec) ([]SourceSpec, []string) {
	out := make([]SourceSpec, 0, len(specs))
	var dropped []string
	for _, s := range specs {
		if codingOnlySources[s.Name] {
			dropped = append(dropped, s.Name)
			continue
		}
		out = append(out, s)
	}
	return out, dropped
}

// earlierRoundsSubheading opens the earlier rounds' results in the node
// returns; splitEarlierRounds finds them by it.
const earlierRoundsSubheading = "### Resolved in earlier rounds\n\n"
