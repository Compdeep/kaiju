// What a tool is, and the interfaces one may also implement.
//
// A tool is a capability the agent can call: bash, web_search, file_read. It is
// registered, it is executed, and it is what a plan step names.
//
// This file was called skill.go, which is a different thing — a SKILL.md card
// is guidance, and it reaches the registry only when it dispatches to a tool
// (see skillmd.SkillMD). Reading the interface here under that name is where
// the two senses blurred: variables holding a Tool were called skill in a dozen
// places, and one word was doing two jobs.
package toolapi

import (
	"context"
	"encoding/json"
	"time"

	"github.com/Compdeep/kaiju/agent/llm"
)

// Impact tiers for tool classification (IGX Triad Gate). Values are ranks
// on the same scale as the intent registry's builtin ranks — the gate
// compares impact and intent directly. These ranks are locked by invariant
// (UpdateIntent rejects rank changes on builtins), so tool authors can
// safely hardcode them.
const (
	ImpactObserve = 0   // read-only, no side effects
	ImpactAffect  = 100 // reversible side effects
	ImpactControl = 200 // irreversible / destructive
)

/*
 * Tool is the interface for agent capabilities (compiled builtins and SKILL.md wrappers).
 * desc: Core abstraction that every tool must implement; declares its IGX impact level at compile time.
 */
type Tool interface {
	/*
	 * Name returns the tool's unique identifier.
	 * desc: Returns the canonical name used for registry lookups and LLM function-calling
	 * return: the tool name string
	 */
	Name() string

	/*
	 * Description returns a human-readable summary of the tool.
	 * desc: Provides the description sent to the LLM in the function-calling schema
	 * return: a short description string
	 */
	Description() string

	/*
	 * Parameters returns the JSON Schema for the tool's input parameters.
	 * desc: Supplies the parameter schema in OpenAI function-calling format
	 * return: raw JSON representing the parameter schema
	 */
	Parameters() json.RawMessage

	/*
	 * Impact returns the IGX impact tier for the given params.
	 * desc: States how far this call reaches — observe, affect, control — so the
	 *       gate can decide whether the caller's intent covers it. Impact is the
	 *       word this package uses for the idea everywhere else.
	 * param: params - the parameters that will be passed to Execute
	 * return: impact tier integer (0, 1, or 2; the intent registry maps
	 *         these to the configured intent levels)
	 */
	Impact(params map[string]any) int

	/*
	 * Execute runs the tool with the given parameters.
	 * desc: Performs the tool's action and returns the result as a string
	 * param: ctx - context for cancellation and value propagation
	 * param: params - the input parameters matching the declared schema
	 * return: the result string and any error encountered
	 */
	Execute(ctx context.Context, params map[string]any) (string, error)
}

/*
 * GetImpact returns the tool's declared impact for the given params.
 * desc: Convenience wrapper that calls Impact on the tool
 * param: t - the tool to query
 * param: params - the parameters to evaluate impact for
 * return: the IGX impact tier integer
 */
func GetImpact(t Tool, params map[string]any) int {
	return t.Impact(params)
}

/*
 * Outputter is an optional interface for tools that return structured JSON.
 * desc: Declares output fields so the executive can wire valid ${step.N.field} placeholders and the scheduler can validate field paths; tools returning plain text do not implement this
 */
type Outputter interface {
	/*
	 * OutputSchema returns the JSON Schema describing the Execute return value.
	 * desc: Provides the output schema so downstream tools can reference fields via ${step.N.field} placeholders
	 * return: raw JSON representing the output schema, or nil
	 */
	OutputSchema() json.RawMessage
}

/*
 * Excerpting is an optional interface for a tool whose result carries only part
 * of what it produced, beside a file holding all of it.
 * desc: A tool that cuts a value down to what fits a prompt while writing the whole of it to a file declares that pair here, so a step wired to the part is refused instead of answering from a fraction and reporting the answer as if it covered everything; a tool that returns all of what it produced does not implement this
 */
type Excerpting interface {
	/*
	 * Excerpts declares each cut field beside the field naming the whole of it.
	 * desc: Read when a ${step.N.field} reference is about to be substituted
	 * return: one entry per cut field, or nil
	 */
	Excerpts() []Excerpt
}

// Excerpt names one field that carries part of what a tool produced, the fields
// naming the whole of it and its size, and what a caller should reference
// instead. Only the tool knows which of its fields is a cut copy of which file,
// so this is declared here and the engine keeps no list of its own — an engine
// holding tool field names would have to be edited every time a tool gained or
// renamed one.
type Excerpt struct {
	Field string // the payload field carrying only part of what was produced
	Whole string // the payload field naming the file that holds all of it
	// One of Size or Flag says whether this call was actually cut. Size names a
	// field holding the whole thing's size in bytes, compared against what came
	// back. Flag names a boolean the tool already sets when it cut something —
	// preferred when a tool has one, since it is the tool's own answer rather
	// than a comparison standing in for it. A tool declaring neither is never
	// treated as cut, because there would be nothing to tell from.
	Size string
	Flag string
	Use  string // the tool's own words for what to reference instead, and why
}

/*
 * GetExcerpts returns what a tool declared about its cut fields.
 * desc: Checks whether the tool implements Excerpting; a tool that does not returns nil and is treated as returning everything it produced
 * param: t - the tool to query
 * return: the declared entries, or nil
 */
func GetExcerpts(t Tool) []Excerpt {
	if e, ok := t.(Excerpting); ok {
		return e.Excerpts()
	}
	return nil
}

// TypedExecutor is the typed output path: a tool returns a ToolMessage envelope
// directly instead of a marshalled string, so the dispatcher stores the typed
// body with no JSON round-trip and consumers read Status/Data off it rather than
// grepping the raw string. Tools we control implement this; opaque tools
// (plugins, skill-md wrappers) stay on plain Execute and are wrapped as text.
type TypedExecutor interface {
	ExecuteTyped(ctx context.Context, params map[string]any) (ToolMessage, error)
}

/*
 * GetOutputSchema returns the tool's declared output schema, or nil
 * if the tool does not implement the Outputter interface.
 * desc: Checks whether the tool implements Outputter and returns its schema
 * param: t - the tool to query
 * return: the output JSON Schema or nil if not an Outputter
 */
func GetOutputSchema(t Tool) json.RawMessage {
	if o, ok := t.(Outputter); ok {
		return o.OutputSchema()
	}
	return nil
}

/*
 * Addressed is an optional interface for a tool whose calls do not all go to
 * the same place.
 * desc: A throttle is enforced per destination rather than per tool, and a tool
 *       that does not implement this has one destination — itself. Ten calls to
 *       one service must be spaced; ten calls to ten services must not, and only
 *       the tool can tell those apart, because only the tool knows what its own
 *       parameters name.
 *
 *       The key is opaque and is only ever compared with another key from the
 *       same tool. Nothing outside the tool parses it, so what goes in it is the
 *       tool's business: a host, an account, a device, a database. Return "" when
 *       the parameters do not say, and the call is treated as going wherever the
 *       tool's unaddressed calls go.
 */
type Addressed interface {
	/*
	 * Destination names where this call will go.
	 * param: params - the parameters the call will be made with
	 * return: an opaque key, or "" when the parameters do not say
	 */
	Destination(params map[string]any) string
}

/*
 * GetDestination returns the destination a call is addressed to, or "" for a
 * tool that does not distinguish its calls.
 * param: t - the tool to query
 * param: params - the parameters the call will be made with
 * return: the tool's key for this call, or ""
 */
func GetDestination(t Tool, params map[string]any) string {
	if d, ok := t.(Addressed); ok {
		return d.Destination(params)
	}
	return ""
}

/*
 * Grouped is an optional interface a tool implements to name the groups of work
 * it belongs to, from Groups.
 * desc: Preflight picks the groups a request needs, and the planner is shown
 *       only the tools in them. A tool in several groups is shown once.
 *
 *       A tool that names no group is always shown. Silence must not remove a
 *       capability, so a tool an application wrote without groups, or the
 *       shell, is never lost to a wrong pick.
 */
type Grouped interface {
	// Groups names the groups this tool belongs to, each a Name from Groups.
	Groups() []string
}

// Group is one kind of work a request can need, as preflight is shown it.
type Group struct {
	Name  string
	About string // what a request in this group asks for, in plain words
}

// The group names, for tools to declare.
const (
	GroupWeb       = "web"
	GroupBrowser   = "browser"
	GroupFiles     = "files"
	GroupDocuments = "documents"
	GroupCode      = "code"
	GroupData      = "data"
	GroupOSProcess = "os_process"
	GroupOSInfo    = "os_info"
	GroupMemory    = "memory"
	GroupKaiju     = "kaiju"
)

// Groups is every group preflight can pick, in the order it is shown them.
var Groups = []Group{
	{GroupWeb, "find or read information on the public web: search, read a page, research a topic with sources, current facts, news, prices, weather"},
	{GroupBrowser, "act in the person's own open Chrome browser: tabs, clicking, typing, reading or screenshotting what is on screen"},
	{GroupFiles, "list, read, create, change, move, archive or unpack files and folders"},
	{GroupDocuments, "read the content of documents and images: PDF, Word, Excel, PowerPoint, text files, pictures"},
	{GroupCode, "write, run, debug or build code, scripts, apps or websites; work in a repository with git"},
	{GroupData, "calculate, analyse or transform data; statistics; charts and tables; converting between formats"},
	{GroupOSProcess, "running programs and services on this machine: list, start, stop, restart or kill them"},
	{GroupOSInfo, "facts about this machine: hardware, operating system, disk space, memory use, environment variables, network interfaces, clipboard"},
	{GroupMemory, "remember facts about the person, recall them, or search past conversations"},
	{GroupKaiju, "kaiju itself: its plugins, and showing things in its side panel"},
}

// ToolGroups returns the groups a tool names, or nil when it names none.
func ToolGroups(t Tool) []string {
	if g, ok := t.(Grouped); ok {
		return g.Groups()
	}
	return nil
}

/*
 * Throttled is an optional interface that tools can implement to declare
 * a minimum interval between consecutive invocations.
 * desc: Allows tools to rate-limit themselves. The interval is enforced per
 *       destination — see Addressed — so a tool whose calls reach different
 *       services throttles each of them separately, and a tool with one
 *       destination throttles as a whole.
 */
// EngineSet is implemented by a tool whose call may carry parameters the engine
// puts there itself.
//
// A tool's Parameters() is two things at once: what a plan may write, and what
// the dispatcher will accept. Those are the same for almost every tool and
// differ for the few the engine grafts nodes for — compute's deep mode is the
// one today, where an architect's reply becomes a coder node carrying fields no
// model wrote. Declaring those in the schema would offer them to the planner and
// send them to the provider inside the plan document, where a shape strict
// cannot express takes every tool's branch with it.
//
// A tool that does not implement this is unaffected: its schema is the whole of
// what it accepts, which is the ordinary case.
type EngineSet interface {
	/*
	 * EngineSetParams names parameters the engine sets rather than the planner.
	 * desc: Accepted at dispatch in addition to the schema's own properties, and
	 *       still refused in a plan, where naming one would be a guess.
	 * return: the parameter names, or nil.
	 */
	EngineSetParams() []string
}

/*
 * EngineSetParamsOf returns the parameters a tool says the engine sets.
 * desc: Nil for a tool that does not implement EngineSet, which is the
 *       ordinary case and means its schema is the whole of what it accepts.
 * param: tool - the tool to ask.
 * return: the names, or nil.
 */
func EngineSetParamsOf(tool Tool) []string {
	if es, ok := tool.(EngineSet); ok {
		return es.EngineSetParams()
	}
	return nil
}

type Throttled interface {
	/*
	 * Throttle returns the minimum interval between consecutive invocations.
	 * desc: Declares how long the scheduler must wait between calls to this tool
	 * return: the minimum duration between invocations, or zero for no throttle
	 */
	Throttle() time.Duration
}

/*
 * GetThrottle returns the tool's declared throttle interval, or zero
 * if the tool does not implement the Throttled interface.
 * desc: Checks whether the tool implements Throttled and returns its interval
 * param: t - the tool to query
 * return: the throttle duration or zero if not throttled
 */
func GetThrottle(t Tool) time.Duration {
	if th, ok := t.(Throttled); ok {
		return th.Throttle()
	}
	return 0
}

/*
 * DisplayHint tells the frontend to show tool output in the composable panel.
 * desc: Carries rendering metadata so the frontend knows which panel plugin to use and what content to display
 */
type DisplayHint struct {
	Plugin  string `json:"plugin"`            // panel plugin id
	Title   string `json:"title,omitempty"`   // tab label
	Path    string `json:"path,omitempty"`    // file path (for file-based content)
	Content string `json:"content,omitempty"` // inline content (for ephemeral push)
	Mime    string `json:"mime,omitempty"`    // content type hint
	Line    int    `json:"line,omitempty"`    // scroll-to line (code plugin)
}

/*
 * Displayer is an optional interface for tools that want to push results to the panel.
 * desc: The scheduler checks for this after Execute and emits a panel_show SSE event with the returned hint
 */
type Displayer interface {
	/*
	 * DisplayHint returns panel rendering metadata for this execution.
	 * desc: Produces a hint telling the frontend how to display the tool's output
	 * param: params - the parameters that were passed to Execute
	 * param: result - the string returned by Execute
	 * return: a DisplayHint pointer or nil if no panel display is needed
	 */
	DisplayHint(params map[string]any, result string) *DisplayHint
}

/*
 * GetDisplayHint returns the tool's display hint for the given execution, or nil.
 * desc: Checks whether the tool implements Displayer and returns its hint
 * param: t - the tool to query
 * param: params - the parameters that were passed to Execute
 * param: result - the string returned by Execute
 * return: a DisplayHint pointer or nil if the tool is not a Displayer
 */
func GetDisplayHint(t Tool, params map[string]any, result string) *DisplayHint {
	if d, ok := t.(Displayer); ok {
		return d.DisplayHint(params, result)
	}
	return nil
}

/*
 * ToolMeta is an optional interface for enriched metadata.
 * desc: Provides source and invocability info; only SkillMD wrappers implement this, builtins do not need to
 */
type ToolMeta interface {
	/*
	 * Source returns the origin of the tool.
	 * desc: Identifies whether the tool is a compiled builtin or a SKILL.md wrapper
	 * return: "builtin" or "skillmd"
	 */
	Source() string

	/*
	 * IsUserInvocable reports whether the user can trigger this tool via a slash command.
	 * desc: Determines if the tool is directly callable by the user from the chat input
	 * return: true if the tool supports /slash-command invocation
	 */
	IsUserInvocable() bool
}

/*
 * dataDirKey is the context key for overriding the data directory.
 * desc: Private key type used with context.WithValue to store a data directory path
 */
type dataDirKey struct{}

/*
 * WithDataDir returns a context carrying an alternate data directory.
 * desc: Injects a data directory override into the context for retrieval tools
 * param: ctx - the parent context
 * param: dir - the directory path to store
 * return: a new context containing the directory override
 */
func WithDataDir(ctx context.Context, dir string) context.Context {
	return context.WithValue(ctx, dataDirKey{}, dir)
}

/*
 * DataDir returns the data directory override from ctx, or fallback if none set.
 * desc: Extracts the data directory from context, falling back to the provided default
 * param: ctx - the context to check for a directory override
 * param: fallback - the default directory if no override is present
 * return: the data directory path string
 */
func DataDir(ctx context.Context, fallback string) string {
	if v, ok := ctx.Value(dataDirKey{}).(string); ok && v != "" {
		return v
	}
	return fallback
}

/*
 * ToToolDef converts a Tool to an OpenAI function calling ToolDef.
 * desc: Maps the tool's name, description, and parameter schema into the LLM ToolDef format
 * param: t - the tool to convert
 * return: an llm.ToolDef ready for inclusion in a chat completion request
 */
func ToToolDef(t Tool) llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name:        t.Name(),
			Description: t.Description(),
			Parameters:  t.Parameters(),
		},
	}
}

// ─── Target requirement ─────────────────────────────────────────────────────

// Targeted is an optional interface a tool implements to say whether it runs
// on a nominated target.
//
// The engine can dispatch a step to a target (see RemoteExecutor) but has no
// way to know which tools that makes sense for. A tool aggregating data the
// agent already holds should never carry one; a tool inspecting a host is
// meaningless without one. Declaring it here lets the planner be told the
// difference, and lets a bad plan be rejected before it runs rather than
// failing at dispatch.
//
// Same shape as Impact: the tool author states a property about the tool, and
// compiled code acts on it.
type Targeted interface {
	// RequiresTarget reports whether a step calling this tool must name the
	// target to run on.
	RequiresTarget() bool
}

// InteractiveOnly is an optional interface a tool implements to say it only
// makes sense when somebody is there to see the result.
//
// Some tools exist to be asked for. Approving a change, signing something off,
// escalating to a person: each records a human's judgement, and a run with
// nobody watching has none to record. Offering them to an unattended run
// invites a model to manufacture the judgement itself.
//
// Same shape as Impact and Targeted: the tool author states a property, and
// compiled code acts on it.
type InteractiveOnly interface {
	// RequiresHuman reports whether this tool should be offered only when a
	// person is present to have asked for it.
	RequiresHuman() bool
}

// RequiresHuman reports whether a tool should be withheld from unattended runs.
//
// Tools that do not implement InteractiveOnly default to FALSE — usable on any
// run. That is the opposite default to RequiresTarget, and deliberately so:
// most work is meant to happen unattended, and defaulting the other way would
// empty the tool list of every automated run. The failure this guards against
// is narrow, so the declaration is narrow too.
func RequiresHuman(t Tool) bool {
	if v, ok := t.(InteractiveOnly); ok {
		return v.RequiresHuman()
	}
	return false
}

// PlatformDescribed is an optional interface a tool implements when what it
// tells a planner depends on the platform it runs on.
//
// A plan is written on one machine and a step may run on another. A tool
// built here describes this machine: bash says "POSIX shell" on Linux, while
// the same step sent to a Windows target runs through PowerShell there. Given
// the target's platform, the tool returns a copy of itself as it is built on
// that platform, and the planner is shown that copy's description and
// parameters. The copy is for describing only; nothing runs it.
type PlatformDescribed interface {
	// ForPlatform returns the tool as built on platform ("windows", "linux"),
	// or the tool itself when it has nothing different to say there.
	ForPlatform(platform string) Tool
}

// ForPlatform returns t as it describes itself on platform: the tool's own
// copy when it implements PlatformDescribed and platform is set, t otherwise.
func ForPlatform(t Tool, platform string) Tool {
	if platform == "" {
		return t
	}
	if v, ok := t.(PlatformDescribed); ok {
		if c := v.ForPlatform(platform); c != nil {
			return c
		}
	}
	return t
}

// RequiresTarget reports whether a tool must be given a target.
//
// Tools that do not implement Targeted default to true: most tools act on a
// specific target, and defaulting the other way would silently let a step
// omit the target and run somewhere unintended. An application with no notion
// of remote execution never sets one, so the default costs it nothing.
func RequiresTarget(t Tool) bool {
	if v, ok := t.(Targeted); ok {
		return v.RequiresTarget()
	}
	return true
}

// TargetSubject is an optional interface a tool implements to say which
// targets its arguments make it act on.
//
// A step's target says where a tool runs. Some tools run in one place and act on
// a target named in their arguments: removing a target from a network, or
// changing what is recorded about one. The engine holds a run to the targets
// its scope allows, and without this it would see only where such a tool runs,
// never the target it acts on.
//
// Same shape as Targeted: the tool author states a property, and compiled code
// acts on it.
type TargetSubject interface {
	// ActsOn returns the targets these arguments make the tool act on, other
	// than the one it runs on. Empty when they name none.
	ActsOn(params map[string]any) []string
}

// ActsOn reports the targets a tool's arguments name for it to act on.
//
// Tools that do not implement TargetSubject name none: an argument is not a
// target unless the tool says so.
func ActsOn(t Tool, params map[string]any) []string {
	if v, ok := t.(TargetSubject); ok {
		return v.ActsOn(params)
	}
	return nil
}

/*
 * RetryVerdict is what a tool says about a failure it just returned.
 * desc: Three answers, not two. A tool that has no opinion says so — Unknown —
 *       and the engine falls back to reading the error text, which is what it
 *       did before any tool answered at all.
 */
type RetryVerdict int

const (
	RetryUnknown RetryVerdict = iota // no opinion; the engine decides
	RetryNever                       // trying again cannot work
	RetryAfter                       // worth another attempt, after Wait
)

/*
 * RetryAdvice is a tool's judgement on its own failure.
 * desc: Why is prose for the log and the worklog. It matters more than the
 *       verdict: the reflector plans its next move from the text, and "rate
 *       limited" and "the host served a bot challenge" lead to different plans.
 */
type RetryAdvice struct {
	Verdict RetryVerdict
	Wait    time.Duration // honoured on RetryAfter, ignored otherwise
	Why     string
}

/*
 * Retryable is an optional interface a tool implements to judge its OWN
 * failures.
 * desc: The engine reads an error string and guesses from patterns in it. That
 *       guess is only as good as what survives into the string, and for a fetch
 *       almost nothing does: an HTTP 429 that means "you have asked too often"
 *       and an HTTP 429 that means "prove you are a browser" arrive as the same
 *       nine characters. The body tells them apart and the tool is the only
 *       thing holding it.
 *
 *       So the judgement is made where the evidence is, and the engine asks
 *       instead of guessing. A tool that implements nothing keeps the guess —
 *       see ToolRetryAdvice.
 */
type Retryable interface {
	/*
	 * RetryAdvice judges a failing result this tool produced.
	 * param: m - the envelope the tool returned, error status and all.
	 * return: the verdict, RetryUnknown when the tool cannot tell.
	 */
	RetryAdvice(m ToolMessage) RetryAdvice
}

/*
 * ToolRetryAdvice asks a tool what it makes of its own failure.
 * desc: Unknown for every tool that does not implement Retryable, which is the
 *       answer that leaves the engine's own classification in charge.
 * param: t - the tool that failed.
 * param: m - the envelope it returned.
 * return: the tool's advice, or RetryUnknown.
 */
func ToolRetryAdvice(t Tool, m ToolMessage) RetryAdvice {
	if r, ok := t.(Retryable); ok {
		return r.RetryAdvice(m)
	}
	return RetryAdvice{Verdict: RetryUnknown}
}
