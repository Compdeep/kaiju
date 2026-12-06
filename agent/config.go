package agent

import (
	"context"
	"io/fs"
	"net/http"
	"time"

	"github.com/Compdeep/kaiju/agent/llm"
)

// Configuration.
//
// Config is grouped rather than flat. It had grown to sixty fields with model
// credentials next to file paths next to execution limits, which told an
// application nothing about which of them it actually had to think about.
//
// The groups are embedded, so field access is unchanged: cfg.MaxNodes and
// cfg.DataDir still read exactly as before, and no code inside this package
// needed touching. Only construction changes, which is the one place the
// grouping is worth anything — a caller now fills in the two or three groups
// its situation calls for and can see at a glance what it has left alone.
//
// Everything has a working zero value. An application that supplies only a
// model and a data directory gets a functioning agent.
//
// A field marked "Set at run time: X" is also reachable after New, through that
// method on *Agent. Those are the fields something reads while a run is going,
// so an operator changing one on a live service does not have to restart. Every
// other field is read once, at construction, and there is no third way in: New
// takes this struct by value, so changing your own copy afterwards reaches
// nothing.
//
// Two setters have no field here, because they configure something this struct
// does not hold: SetToolReach changes a tool's reach in the registry, and
// SetClearanceChecker installs the checker asked on every gated call.

/*
 * Config holds agent configuration.
 * desc: Seven groups — models and credentials, paths, node identity, the DAG
 *       engine, skill routing, compute, and the handlers an embedding
 *       application supplies.
 */
type Config struct {
	ModelConfig
	PathConfig
	IdentityConfig
	DAGConfig
	RoutingConfig
	ComputeConfig
	Handlers
}

// ModelConfig is which models are called, and with what credentials.
//
// There are three levels. The main model is the fallback for everything. The
// executor is a cheaper lane for reflection, observation and micro-planning.
// The per-lane choices override a single stage. Each level falls back to the
// one above field by field, so naming only a cheaper model for a lane inherits
// the endpoint and key from the main model.
type ModelConfig struct {
	// LLMProvider names the provider for the main model ("openai",
	// "anthropic", "openrouter", "bedrock"). Empty defaults to openai.
	//
	// Set at run time: SetLLMClient, with the three fields below.
	LLMProvider string
	LLMEndpoint string
	LLMAPIKey   string
	LLMModel    string
	// LLMReasoning is "on", "off", or empty for the model's own default. Only
	// the reasoning lane reads it; see internal/config.LLMConfig.Reasoning.
	// Set at run time: SetReasoning.
	LLMReasoning string

	// AggregatorReasoning is whether the aggregator, which writes the final
	// answer from what the run gathered, thinks first: "on", "off", or empty
	// for the lane's own rule. Separate from LLMReasoning so a deployment can
	// keep the planner thinking and have the write-up not, or the other way.
	AggregatorReasoning string

	// DirectAnswerAsChat is whether a turn the planner answers without running
	// anything is written by the chat lane (Converse) from the request and the
	// conversation, instead of the aggregator re-voicing the planner's line.
	//
	// The planner writes that line while planning, and the aggregator is told
	// to add nothing to it, so a request for a piece of writing came back as
	// one sentence reworded. The chat lane writes it as plain chat mode would.
	// Off by default: an application that relies on the aggregator's rule that
	// nothing is added to what the planner established keeps it.
	DirectAnswerAsChat bool

	// LLMReasoningEffort is how hard to think when thinking: minimal, low,
	// medium, high, xhigh or max, or empty to say nothing. A different question
	// from LLMReasoning, which is whether to think at all — a model may answer
	// one and ignore the other, and the catalog records which.
	//
	// A run may override it; see Trigger.ReasoningEffort.
	LLMReasoningEffort string

	// Providers is the credential catalog for per-request model routing,
	// keyed by provider name (openai, anthropic, openrouter, selfhosted, …).
	// Built into one llm.Client per provider at boot; a request selects a
	// provider+model and kaiju routes to the matching keyed client. Keys live
	// only here — requests carry a selection, never a key.
	//
	// Set at run time: SetProvider, one entry at a time.
	Providers map[string]ProviderCreds

	Temperature float64
	MaxTokens   int
	RateLimit   int

	// The executor is the cheaper lane used for reflection, observation and
	// micro-planning. Empty fields fall back to the main model, so it can be
	// configured partially or not at all.
	//
	// Set at run time: SetExecutorClient, with the three fields below.
	ExecutorProvider string
	ExecutorEndpoint string
	ExecutorAPIKey   string
	ExecutorModel    string

	// Per-lane model choices. Empty leaves that lane on the main model.
	// Set at run time: SetVisionModel.
	VisionProvider, VisionModel string
	// Set at run time: SetChatModel.
	ChatProvider, ChatModel string
	// Set at run time: SetRouteModel.
	RouteProvider, RouteModel string
	// Set at run time: SetAnswerModel.
	AnswerProvider, AnswerModel string

	// Limits reports a model's published token limits, so a call can size its
	// reply cap against the model rather than against a constant. Nil switches
	// the mechanism off and every call keeps the cap it already had; the same
	// happens per model when the lookup returns zeroes, so a model missing from
	// the application's catalog is safe rather than broken.
	Limits ModelLimits

	// Thinks reports whether a model reasons before it answers. Two clocks read
	// it, and they have to move together: a call by such a model is given twice
	// the request deadline (see llm.thinkingRequestTimeout) and a run whose
	// reasoning lane uses one is given twice the wall clock, because a call
	// deadline the run cannot accommodate is not a deadline — the run is
	// cancelled by the shorter clock and the error names neither.
	//
	// Nil, or a model the application's catalog does not carry, means the
	// ordinary deadlines. An unknown model waits the same as one that does not
	// think, which is the safe answer rather than the generous one.
	Thinks ModelThinks

	// Catalog is everything about a model in one lookup — its limits, and what
	// it does with an instruction to think. It supersedes Limits and Thinks,
	// which are read only when it is nil.
	//
	// Nil, or a model it does not carry, leaves every call exactly as its caller
	// wrote it, so an application that supplies nothing is unaffected by any of
	// what reads this.
	Catalog ModelCatalog

	// PromptScale narrows every cap that carries content into a prompt, from 0
	// to 1. Unset — or any value outside that range — means 1, which is the
	// caps exactly as budgets.go states them, so a deployment that says nothing
	// is unchanged.
	//
	// It exists because a cap resolves against the model's WINDOW, and a large
	// window makes every cap pin to its ceiling at once: measured on a 262,144
	// token deployment, one step could contribute 32,000 characters and one
	// file read 16,000, each of them legal, three of them a prompt that timed
	// out at the client's 180-second deadline.
	//
	// Not every cap moves with it, and not by the same amount — see Weight in
	// budgets.go, where each says what it feels and why. A cap whose truncation
	// removes a capability or breaks a syntax is exempt, so scaling this down
	// makes prompts smaller and never makes a reply invalid.
	PromptScale float64

	// LLMTransport replaces how requests to the model reach it, for an
	// application whose model is not at the other end of a socket. Nil is the
	// ordinary case and leaves every client exactly as it was.
	//
	// It applies to every client this agent builds, including the ones
	// SetLLMClient and SetExecutorClient rebuild at run time — a transport that
	// survived construction but not a hot swap would work until the first time
	// somebody changed the model, which is the kind of fault that is found in
	// production rather than in a test.
	LLMTransport http.RoundTripper
}

// ModelLimits reports what a model can take in and give back, in tokens. Zero
// for either means the caller does not know, not that the limit is zero.
//
// An alias, not a second type: it is handed straight to the clients that size
// their replies with it, and a distinct type would need an adapter at every
// construction for no gain.
type ModelLimits = llm.ModelLimits

// ModelThinks reports whether a model reasons before it answers.
type ModelThinks = llm.ModelThinks

// ModelCatalog answers for one model: its limits and what it does with a
// reasoning instruction.
type ModelCatalog = llm.Catalog

// PathConfig is where the agent reads and writes.
type PathConfig struct {
	DataDir     string
	Workspace   string // where files are written (cwd in CLI mode, sandbox in web mode)
	MetadataDir string // where blueprints, worklog, sessions live (.kaiju/ in CLI, same as workspace in web)
	CLIMode     bool   // true = workspace is cwd, no project/ prefix, .kaiju/ for metadata

	// BuiltinSkills are skill cards the application compiled into its own
	// binary, laid out as <name>/SKILL.md at the root of the filesystem.
	//
	// The engine's own cards load first and these load over them, so a card
	// sharing a name with one of the engine's replaces it. Nil means the
	// application ships none, which is the ordinary case; cards on disk are a
	// separate matter and override both.
	BuiltinSkills fs.FS
}

// IdentityConfig is who this agent is and how much authority it starts with.
//
// "Node" here means a machine, not a step in a plan — the one place in this
// package where the word carries the other meaning. See O4 in the design notes.
type IdentityConfig struct {
	NodeID   string
	NodeRole string // "node" or "coordinator"
	// NodeClearance is the IGX clearance ceiling (0 = default 1).
	//
	// Set at run time: SetClearance.
	NodeClearance int
	// ClearanceCeiling, when set, is asked on every read of the clearance,
	// which is never more than it returns: a limit set outside the program,
	// which SetClearance cannot raise past.
	ClearanceCeiling func() int
}

// DAGConfig governs the optimistic parallel execution engine: how large a plan
// may get, how many times it may reconsider, and when it is cut off.
type DAGConfig struct {
	// Set at run time: SetDAGEnabled.
	DAGEnabled bool
	// "reflect", "nReflect", "orchestrator" (default: "orchestrator").
	// Set at run time: SetDAGMode.
	DAGMode string

	MaxTurns         int
	MaxNodes         int
	MaxPerSkill      int
	MaxLLMCalls      int
	MaxObserverCalls int // separate budget for observer LLM calls (default: 50)
	BatchSize        int // nodes completed before injecting reflection in nReflect mode (default: 5)

	// max investigation cycles (Holmes + fix attempts) before forcing conclude
	// (default: 1). Set at run time: SetPlanLimits, with MaxReplans below.
	MaxInvestigations int
	// max EXPAND replan cycles (successful batch → executive plans next steps)
	// before forcing conclude (default: 3). Set at run time: SetPlanLimits.
	MaxReplans     int
	MaxHolmesIters int // max ReAct iterations per Holmes investigation (default: 5)

	// "chat" (never plans), "auto" (the router decides) or "agent" (always plans).
	// Set at run time: SetExecutionMode.
	ExecutionMode string
	DAGWallClock  time.Duration
	// MaxConcurrentInvestigations is the scheduler worker-pool size; 0 =>
	// defaultConcurrency (1). Raise once per-principal fairness lands.
	//
	// Set at run time: SetConcurrency, which resizes the live pool.
	MaxConcurrentInvestigations int
}

// RoutingConfig decides which skills a query reaches, and what the agent is
// told about itself before it starts.
type RoutingConfig struct {
	// Tool search. When enabled, the engine embeds every registered tool once
	// and ranks the registry against what each plan is trying to do; without it
	// the ranking is on words alone, which is all a registry small enough to
	// show whole needs. Endpoint, key and model fall back to the LLM's own.
	//
	// TopK, Threshold and AlwaysInclude used to live here. They configured a
	// ranker that returned a fixed number of tools above a fixed score, and
	// both numbers were the wrong shape: what the planner can be shown is
	// decided by how much of its prompt the tool index fills, not by a count,
	// and a tool that must always be visible is a property of the tool, not of
	// a list somebody has to maintain. See agent/toolfind.
	EmbeddingsEnabled bool
	EmbedEndpoint     string
	EmbedAPIKey       string
	EmbedModel        string
	ClassifierEnabled bool // enable per-query skill card classification (extra LLM call)

	// CustomSystemPrompt is prepended to every system prompt the agent sends.
	//
	// There is no path field beside it. An application that keeps a BOOT.md
	// calls ParseBootMD with its own path and then ApplyToConfig, which puts the
	// file's body here and its other settings on the rest of this Config. A path
	// field would be a second place to say where the file lives, and nothing in
	// the engine would open it.
	CustomSystemPrompt string
}

// ComputeConfig governs compute nodes — steps that run generated code rather
// than call a tool.
type ComputeConfig struct {
	// ComputeTimeout bounds one run of the code a compute step wrote — the step
	// that executes it, not the model call that produced it. Zero leaves the
	// shell's own default, which is 60s.
	ComputeTimeout time.Duration
	DisableCoding  bool // when true, deep compute (architect/codebase building) is refused; shallow analytical compute still works
}

// Handlers are the application's functions, which this package calls at fixed
// points in a run.
//
// Each is a function the application writes and hands over once, at
// construction. This package holds the reference and calls it when it reaches
// the point that needs it — Admit before a run starts, AllowTool before each
// tool call, Answer when a run finishes. The call is synchronous: the run waits
// for the answer.
//
// Ten are functions and three are interfaces with one or two methods. The
// difference is only how many questions each answers.
//
// Each is optional, and nil means the question is never asked rather than that
// something is broken. An application that never sends work to another target
// leaves Remote and ResolveTarget unset, and targets are then inert.
//
// They were called Capabilities, which described the first few — Remote lets
// the agent reach another target, Store lets it record — and stopped fitting
// as the struct grew: Admit and AllowTool take an ability away rather than
// adding one, and DescribeTrigger supplies a sentence. What all thirteen have
// in common is that the application handles a question this package cannot
// answer.
//
// These were a dozen Set* methods called after New, which meant a caller had
// to know they existed, which were required, and in what order. Anything
// genuinely settable while running stayed a method — see SetClearance and
// SetToolReach.
// OutputCheckFunc is Handlers.OutputCheck: tool is the step's tool, target
// where it ran ("" for here), result what it returned.
type OutputCheckFunc func(ctx context.Context, tool, target, result string) (checked, note string)

type Handlers struct {
	// Unattended reports whether a run has nobody watching it, which decides
	// whether it may ask a question or use tools that record a person's
	// judgement. Nil uses Trigger.ExecutionMode.
	Unattended UnattendedFunc

	// TokenCategory names the usage bucket a run's spend is counted against.
	// Nil counts interactive callers as chat and everything else as background.
	TokenCategory TokenCategoryFunc

	// Admit decides whether a run may start at all — a licence, a maintenance
	// window, a quota, an operator pause. Nil admits everything. Distinct from
	// Clearance, which decides what a run may DO once it has started.
	Admit AdmitFunc

	// Refine adjusts what preflight concluded, using facts this package cannot
	// have — or replies with a question instead of planning, when the request
	// cannot be acted on as written. Nil leaves preflight's answer standing.
	Refine RefineFunc

	// Answer writes a finished run's final answer, for an application whose
	// result is a structured outcome rather than text for a person to read. Nil
	// leaves every answer to the built-in aggregator, and so does returning
	// nothing for a particular run.
	Answer AnswerFunc

	// AllowTool refuses a tool call for a reason this package cannot know — a
	// rule of the application's own, applied after the engine's own gate has
	// passed the call. Nil allows everything the gate allowed.
	AllowTool AllowToolFunc

	// Clearance decides how much authority a run has.
	Clearance ClearanceChecker

	// Store records completed runs and the actions taken during them. Nil
	// records nothing, and no behaviour depends on the writes succeeding.
	Store EventStore

	// Audit records one gate decision — every tool call, and every refusal of
	// one, with the intent and impact it was judged at and the target it ran
	// on. The engine writes its own file regardless; this is the copy an
	// application can put behind a dashboard, since it cannot read that file.
	//
	// Nil records nothing. Called after the decision, never before it, so
	// nothing waits on the write and a write that fails loses its line and
	// nothing else.
	Audit AuditFunc

	// Remote runs a step on the target its Target names. Nil makes targets
	// inert — every step runs locally, as before targets existed.
	Remote RemoteExecutor

	// OutputCheck reads a tool step's result before any model does, wherever
	// the step ran, and may withhold parts of it (for example lines planted to
	// steer the agent, found with the injscan package). It returns the result
	// to use and a note to put above it; the result unchanged and an empty
	// note leave it as it was. Nil checks nothing.
	OutputCheck OutputCheckFunc

	// Privileged runs, somewhere other than this program, a step for this node
	// that acts on its target (toolapi.RequiresTarget) at a level that allows
	// root (sandbox.AllowsRoot): an application whose own program must not
	// hold root hands the step, as decided, to a privileged program of its
	// own, which may check who decided it before running it. Target is this
	// node's own id. Nil runs such a step here, as before.
	Privileged RemoteExecutor

	// ResolveTarget turns the target a step names into the one it runs on, or
	// refuses it, before the run's scope or Remote sees it. Nil runs every step
	// on the target it names.
	ResolveTarget TargetResolver

	// TargetPlatform names the platform a target runs on: "windows", "linux",
	// or "" when it is not known. A plan is written here and its steps run on
	// the target, so a tool whose description depends on where it runs (bash's
	// shell) is shown to the planner as it is there. Nil, or "", shows every
	// tool as it is on this machine.
	TargetPlatform func(target string) string

	// RunTargets reports which targets a run concerns, for reporting only —
	// nothing is dispatched from it. Nil falls back to the run's own Target.
	RunTargets TargetLister

	// Environment describes the surroundings a run happens in — which targets
	// exist, what is reachable, whatever the application decides the planner
	// should know. Appended verbatim to planning and reflection prompts. Nil,
	// or an empty string, adds nothing.
	//
	// A function rather than an interface: one method, no state, and an
	// interface would be ceremony. This package attaches no meaning to the
	// text — how it is worded is the application's business.
	Environment func() string

	// DescribeTrigger renders a run's starting point as the text the planner
	// reads. It is how an application explains its own kinds of work — an
	// event, a sensor reading, a ticket — without this package knowing what
	// any of them are.
	//
	// Returning "" falls through to the built-in rendering, so an application
	// handles only what it recognises and leaves the rest alone:
	//
	//	cfg.Handlers.DescribeTrigger = func(t Trigger) string {
	//		c, ok := t.Cause.(*MyCause)
	//		if !ok {
	//			return ""          // not mine — use the default
	//		}
	//		return render(c)
	//	}
	//
	// Nil behaves the same as returning "" for everything.
	DescribeTrigger func(Trigger) string

	// DescribeBackground renders what came with the run's starting point and
	// is too long for every stage to read: a host's state, a document, a log.
	// The stages that plan and that answer read it after DescribeTrigger's
	// text. The stage that classifies the request and the stage that decides
	// whether to go on read the request alone: they decide nothing from the
	// background, and measured on one application it was 7.7 KB on every call
	// and a fifth of everything sent.
	//
	// Returning "" or nil means there is none, and every stage reads
	// DescribeTrigger's text as before.
	DescribeBackground func(Trigger) string

	// QueueRank places a background run behind other background work. 0, or
	// nil, is ordinary. A run of higher rank waits while a run of lower rank
	// is queued; runs of one rank keep their order. A chat is never ranked:
	// it goes first as before. The engine attaches no meaning to the number.
	// An application uses it so that one source of work, a target sending
	// far more than its share, waits behind everyone else's instead of
	// delaying it. Ranks above 1000 are read as 1000, and below 0 as 0.
	QueueRank func(Trigger) int
}
