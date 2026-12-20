package main

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/Compdeep/kaiju/sandbox"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Compdeep/kaiju/agent"
	"github.com/Compdeep/kaiju/agent/llm"
	"github.com/Compdeep/kaiju/docs"
	"github.com/Compdeep/kaiju/internal/api"
	"github.com/Compdeep/kaiju/internal/browserbridge"
	"github.com/Compdeep/kaiju/internal/channels"
	"github.com/Compdeep/kaiju/internal/channels/cli"
	"github.com/Compdeep/kaiju/internal/channels/web"
	"github.com/Compdeep/kaiju/internal/config"
	"github.com/Compdeep/kaiju/internal/configapi"
	kaijudb "github.com/Compdeep/kaiju/internal/db"
	"github.com/Compdeep/kaiju/internal/gateway"
	"github.com/Compdeep/kaiju/internal/memory"
	"github.com/Compdeep/kaiju/internal/plugins"
	"github.com/Compdeep/kaiju/internal/skillhub"
	"github.com/Compdeep/kaiju/internal/workspace"
	"github.com/Compdeep/kaiju/tools"
	"github.com/Compdeep/kaiju/ui"
)

var version = "dev"

/*
 * nodeIsClaimed reports whether this node already has an account.
 * desc: The gateway needs it to decide whether a configured wide bind may be
 *       honoured — an unclaimed node hands ownership to its first visitor, so
 *       publishing one gives it away.
 *
 *       Answered as CLAIMED when the database cannot be read, because the
 *       cautious answer here is the one that keeps the listener on this machine.
 *       An error must not read as "no accounts" and unlock a wider bind.
 * param: database - the open database, or nil.
 * return: whether an account exists.
 */
func nodeIsClaimed(database *kaijudb.DB) bool {
	if database == nil {
		return false
	}
	users, err := database.ListUsers()
	if err != nil {
		log.Printf("[kaiju] could not count accounts (%v); treating the node as unclaimed", err)
		return false
	}
	return len(users) > 0
}

func main() {
	// First, before anything else: when this program was started to lock a
	// tool's command, Enter locks it and runs the command instead.
	sandbox.Enter()
	sandbox.Enable(sandbox.Options{Effects: kaijuEffects})

	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	cmd := os.Args[1]
	switch cmd {
	case "chat":
		runChat()
	case "serve":
		runServe()
	case "run":
		if len(os.Args) < 3 {
			fmt.Fprintln(os.Stderr, "usage: kaiju run \"query\"")
			os.Exit(1)
		}
		runOnce(strings.Join(os.Args[2:], " "))
	case "skill", "clawhub":
		runSkillCmd()
	case "user":
		runUserCmd()
	case "config":
		runConfigCmd()
	case "selfcheck":
		runSelfcheck()
	case "version":
		fmt.Printf("kaiju %s\n", version)
	case "help", "--help", "-h":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n", cmd)
		printUsage()
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Println(`kaiju — general-purpose AI assistant

Usage:
  kaiju chat                  Interactive CLI chat
  kaiju serve [--config FILE] Start gateway daemon (API + channels)
              [--plugins a,b]   The plugins this installation should have. If this
                                binary lacks them it rebuilds itself and restarts.
  kaiju selfcheck               Load the named plugins, print what is compiled in,
              [--plugins a,b]   exit non-zero if any is missing. Used to prove a
                                freshly built binary boots before it replaces one.
  kaiju run "query"           One-shot query, print result, exit
  kaiju skill install <slug>  Install skill from ClawHub
  kaiju skill list            List installed skills
  kaiju skill update          Update all ClawHub skills
  kaiju skill info <slug>     Show skill details from registry
  kaiju clawhub <subcommand>  Alias for "kaiju skill" (ClawHub compatibility)
  kaiju user add|remove|list  Manage API users
  kaiju version               Print version
  kaiju help                  Show this help`)
}

// loadConfig finds and loads the config, falling back to defaults.
// resolveConfigPath finds the config file the CLI reads/writes: --config wins,
// then $KAIJU_CONFIG, then the first existing default location, else kaiju.json.
func resolveConfigPath() string {
	for i, arg := range os.Args {
		if arg == "--config" && i+1 < len(os.Args) {
			return os.Args[i+1]
		}
	}
	if p := os.Getenv("KAIJU_CONFIG"); p != "" {
		return p
	}
	for _, p := range []string{"kaiju.json", "kaiju.config.json"} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return "kaiju.json"
}

// positionalArgs returns os.Args[from:] with any "--config <path>" or
// "--plugins <list>" pair removed, so subcommand parsing ignores where the flags
// were placed.
func positionalArgs(from int) []string {
	var out []string
	for i := from; i < len(os.Args); i++ {
		if os.Args[i] == "--config" || os.Args[i] == "--plugins" {
			i++ // skip the value too
			continue
		}
		out = append(out, os.Args[i])
	}
	return out
}

// pluginNamesFromArgs reads the `--plugins a,b` (or repeated `--plugins a
// --plugins b`) override off the command line. kaiju parses args by hand (no flag
// package), so we scan os.Args the same way resolveConfigPath does.
func pluginNamesFromArgs() []string {
	var out []string
	for i, a := range os.Args {
		if a == "--plugins" && i+1 < len(os.Args) {
			out = append(out, splitList(os.Args[i+1])...)
		}
	}
	return out
}

// mergePluginNames unions the config list with any CLI override, de-duplicating
// while preserving first-seen order.
func mergePluginNames(fromCfg, fromArgs []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range append(append([]string{}, fromCfg...), fromArgs...) {
		if s = strings.TrimSpace(s); s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// splitList splits a comma- or space-separated list into trimmed, non-empty items.
func splitList(s string) []string {
	var out []string
	for _, part := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' }) {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// runConfigCmd: `kaiju config show` and `kaiju config set <key> <value>` for the
// knobs an operator flips day-to-day — the chat tool allowlist and the agent
// mode. Writes the JSON config in place.
func runConfigCmd() {
	path := resolveConfigPath()
	cfg, err := config.Load(path)
	if err != nil {
		cfg = config.Default()
	}
	args := positionalArgs(2)

	if len(args) == 0 || args[0] == "show" {
		ce := "true"
		if cfg.Agent.ClassifierEnabled != nil && !*cfg.Agent.ClassifierEnabled {
			ce = "false"
		}
		fmt.Printf("config: %s\n", path)
		fmt.Printf("  chat.tools               = %s\n", strings.Join(cfg.Chat.Tools, ","))
		fmt.Printf("  agent.execution_mode     = %s\n", cfg.Agent.ExecutionMode)
		fmt.Printf("  agent.classifier_enabled = %s\n", ce)
		fmt.Printf("  agent.route_provider     = %s\n", cfg.Agent.RouteProvider)
		fmt.Printf("  agent.route_model        = %s\n", cfg.Agent.RouteModel)
		return
	}

	if args[0] == "set" && len(args) >= 3 {
		key, val := args[1], strings.Join(args[2:], " ")
		switch key {
		case "chat.tools":
			var toolsList []string
			for _, t := range strings.Split(val, ",") {
				if t = strings.TrimSpace(t); t != "" {
					toolsList = append(toolsList, t)
				}
			}
			cfg.Chat.Tools = toolsList
		case "agent.execution_mode":
			if val != "interactive" && val != "autonomous" {
				fmt.Fprintln(os.Stderr, "agent.execution_mode must be 'interactive' or 'autonomous'")
				os.Exit(1)
			}
			cfg.Agent.ExecutionMode = val
		case "agent.classifier_enabled":
			b := val == "true"
			cfg.Agent.ClassifierEnabled = &b
		case "agent.route_provider":
			cfg.Agent.RouteProvider = val
		case "agent.route_model":
			cfg.Agent.RouteModel = val
		default:
			fmt.Fprintf(os.Stderr, "unknown key %q (known: chat.tools, agent.execution_mode, agent.classifier_enabled, agent.route_provider, agent.route_model)\n", key)
			os.Exit(1)
		}
		data, merr := json.MarshalIndent(cfg, "", "  ")
		if merr != nil {
			log.Fatalf("config: marshal: %v", merr)
		}
		if werr := os.WriteFile(path, data, 0600); werr != nil {
			log.Fatalf("config: write %s: %v", path, werr)
		}
		fmt.Printf("set %s = %s  (%s)\n", key, val, path)
		return
	}

	fmt.Fprintln(os.Stderr, "usage: kaiju config [show | set <key> <value>]")
	fmt.Fprintln(os.Stderr, "  keys: chat.tools (comma list, e.g. web_fetch,agent), agent.execution_mode, agent.classifier_enabled")
	os.Exit(1)
}

func loadConfig() *config.Config {
	cfg := findConfig()
	// Every lane's model is checked once, here, because a config file and a
	// custom endpoint both reach the lanes without passing a model picker — and
	// the pickers are the only other place these two catalog fields are read.
	for _, w := range cfg.ModelLaneWarnings() {
		log.Printf("[config] %s", w)
	}
	return cfg
}

// findConfig locates and loads the config, falling back to defaults + env vars.
func findConfig() *config.Config {
	// Check for --config flag
	configPath := ""
	for i, arg := range os.Args {
		if arg == "--config" && i+1 < len(os.Args) {
			configPath = os.Args[i+1]
			break
		}
	}

	if configPath == "" {
		configPath = os.Getenv("KAIJU_CONFIG")
	}

	if configPath != "" {
		cfg, err := config.Load(configPath)
		if err != nil {
			log.Fatalf("config: %v", err)
		}
		return cfg
	}

	// Try default locations
	for _, p := range []string{"kaiju.json", "~/.kaiju/config.json"} {
		cfg, err := config.Load(p)
		if err == nil {
			return cfg
		}
	}

	// Fall back to defaults + env vars
	cfg := config.Default()
	if key := os.Getenv("LLM_API_KEY"); key != "" {
		cfg.LLM.APIKey = key
	}
	if key := os.Getenv("OPENAI_API_KEY"); key != "" && cfg.LLM.APIKey == "" {
		cfg.LLM.APIKey = key
	}
	if key := os.Getenv("ANTHROPIC_API_KEY"); key != "" && cfg.LLM.APIKey == "" {
		cfg.LLM.APIKey = key
		cfg.LLM.Provider = "anthropic"
		cfg.LLM.Endpoint = "https://api.anthropic.com"
		cfg.LLM.Model = "claude-sonnet-4-20250514"
	}
	if key := os.Getenv("OPENROUTER_API_KEY"); key != "" && cfg.LLM.APIKey == "" {
		cfg.LLM.APIKey = key
		cfg.LLM.Provider = "openrouter"
		cfg.LLM.Endpoint = "https://openrouter.ai/api/v1"
		cfg.LLM.Model = "anthropic/claude-sonnet-4"
	}
	cfg.Agent.DataDir = config.Default().Agent.DataDir
	return cfg
}

// createAgent builds the agent from config.
// buildProviderCreds converts the config providers catalog into the agent's
// routing credentials. Keys stay server-side; a request selects a provider by
// name and kaiju resolves it to the keyed client built from these.
func buildProviderCreds(providers map[string]config.ProviderConfig) map[string]agent.ProviderCreds {
	if len(providers) == 0 {
		return nil
	}
	out := make(map[string]agent.ProviderCreds, len(providers))
	for name, p := range providers {
		out[name] = agent.ProviderCreds{
			Type:     p.Type,
			Endpoint: p.Endpoint,
			APIKey:   p.APIKey,
		}
	}
	return out
}

func createAgent(cfg *config.Config) *agent.Agent {
	// Default classifier_enabled to true when not set in config.
	// Explicit false (pointer set to false) disables preflight for testing.
	classifierEnabled := true
	if cfg.Agent.ClassifierEnabled != nil {
		classifierEnabled = *cfg.Agent.ClassifierEnabled
	}

	reasoning := cfg.ReasoningLane()
	agentCfg := agent.Config{
		ModelConfig: agent.ModelConfig{
			LLMProvider: reasoning.Provider,
			LLMEndpoint: reasoning.Endpoint,
			LLMAPIKey:   reasoning.APIKey,
			LLMModel:    cfg.LLM.Model,
			// "on", "off", or empty, which is on wherever the catalog says the
			// model can think. Reasoning lane only.
			LLMReasoning: cfg.LLM.Reasoning,
			// How hard to think when thinking. Asked for only where the catalog
			// says the model acts on it — see agent.thinkingFor.
			LLMReasoningEffort: cfg.LLM.ReasoningEffort,
			// Whether the aggregator thinks, apart from the planner.
			AggregatorReasoning: cfg.Agent.AggregatorReasoning,
			DirectAnswerAsChat:  cfg.Agent.DirectAnswerAsChat == nil || *cfg.Agent.DirectAnswerAsChat,
			Providers:           buildProviderCreds(cfg.Providers),
			Temperature:         cfg.LLM.Temperature,
			MaxTokens:           cfg.LLM.MaxTokens,
			RateLimit:           cfg.Agent.RateLimit,
			// The model catalog is the application's, so the engine asks for the
			// limits rather than carrying a copy of them.
			Limits: configapi.ModelLimits,
			Thinks: configapi.ModelThinks,
			// One lookup for everything about a model, including what it does
			// with an instruction to think. Supersedes the two above.
			Catalog: configapi.Facts,
		},
		PathConfig: agent.PathConfig{
			DataDir:     cfg.Agent.DataDir,
			Workspace:   cfg.Agent.Workspace,
			MetadataDir: cfg.Agent.MetadataDir,
			CLIMode:     cfg.Agent.CLIMode,
		},
		IdentityConfig: agent.IdentityConfig{
			NodeID:        "kaiju-local",
			NodeRole:      "node",
			NodeClearance: cfg.Agent.SafetyLevel,
		},
		DAGConfig: agent.DAGConfig{
			DAGEnabled:                  cfg.Agent.DAGEnabled,
			DAGMode:                     cfg.Agent.DAGMode,
			MaxTurns:                    cfg.Agent.MaxTurns,
			MaxNodes:                    cfg.Agent.MaxNodes,
			MaxPerSkill:                 cfg.Agent.MaxPerSkill,
			MaxLLMCalls:                 cfg.Agent.MaxLLMCalls,
			MaxObserverCalls:            cfg.Agent.MaxObserverCalls,
			BatchSize:                   cfg.Agent.BatchSize,
			MaxInvestigations:           cfg.Agent.MaxInvestigations,
			MaxReplans:                  cfg.Agent.MaxReplans,
			MaxConcurrentInvestigations: cfg.Agent.MaxConcurrent,
			ExecutionMode:               cfg.Agent.ExecutionMode,
			DAGWallClock:                time.Duration(cfg.Agent.WallClockSec) * time.Second,
		},
		RoutingConfig: agent.RoutingConfig{
			ClassifierEnabled: classifierEnabled,
			// Tool search. The block was read from the config file and then
			// dropped here, so agent.embeddings did nothing however it was
			// set — only a BOOT.md could turn it on, and nothing said so.
			EmbeddingsEnabled: cfg.Agent.Embeddings.Enabled,
			EmbedEndpoint:     cfg.Agent.Embeddings.Endpoint,
			EmbedAPIKey:       cfg.Agent.Embeddings.APIKey,
			EmbedModel:        cfg.Agent.Embeddings.Model,
		},
		ComputeConfig: agent.ComputeConfig{
			ComputeTimeout: time.Duration(cfg.Tools.Compute.TimeoutSec) * time.Second,
			DisableCoding:  cfg.Agent.DisableCoding,
		},
	}

	// Bootstrap workspace on first run
	if cfg.Agent.CLIMode {
		if err := workspace.BootstrapCLI(cfg.Agent.Workspace); err != nil {
			log.Printf("[workspace] bootstrap warning: %v", err)
		}
	} else {
		if err := workspace.Bootstrap(cfg.Agent.Workspace); err != nil {
			log.Printf("[workspace] bootstrap warning: %v", err)
		}
	}

	ag, err := agent.New(agentCfg)
	if err != nil {
		log.Fatalf("agent: %v", err)
	}

	// Set executor model (if configured separately, otherwise uses reasoning model)
	if cfg.Executor.Model != "" {
		l := cfg.ExecutorLane()
		ag.SetExecutorClient(l.Provider, l.Endpoint, l.APIKey, cfg.Executor.Model)
		log.Printf("[kaiju] executor model: %s (%s)", cfg.Executor.Model, l.Provider)
	}

	// Register kaiju tools
	reg := ag.Registry()
	if cfg.Tools.Sysinfo.Enabled {
		reg.Replace(tools.NewSysinfo(cfg.Agent.Workspace), "builtin")
	}
	// Coding tools (compute + edit_file), on the tool switch alone.
	//
	// disable_coding is NOT part of this condition any more. It is documented,
	// here and on agent.Config, as refusing deep compute — codebase building —
	// while leaving shallow analytical compute alone, and compute.go enforces
	// exactly that: with the flag set an unstated mode defaults to shallow and
	// only "deep" is refused. Including the flag here meant the tool was never
	// registered, so that chokepoint never ran and shallow arithmetic went with
	// codebase building. A deployment that wants no compute at all sets
	// tools.compute.enabled to false; a caller that wants none for one request
	// leaves it out of the tool list on its token.
	if cfg.Tools.Compute.Enabled {
		reg.Replace(agent.NewComputeTool(ag), "builtin")
		// edit_file rides the same Coder pipeline as compute(shallow), so it
		// follows the same switch.
		reg.Replace(agent.NewEditFileTool(ag), "builtin")
	}
	// debug is the REPAIR super-tool and the only door to Holmes: the executive
	// plans a `debug` step after a failure and the scheduler grafts the first
	// Holmes iteration onto it. Registered unconditionally.
	//
	// It used to sit inside the block above, which meant a deployment with
	// coding off had no root-cause analysis at all — the guard in rca.go that
	// keeps Holmes and drops only the code-fix graft was guarding a path nothing
	// could enter. Diagnosis is not code generation, and turning the second off
	// should not take the first with it.
	reg.Replace(agent.NewDebugTool(ag), "builtin")
	if cfg.Tools.Bash.Enabled {
		reg.Replace(tools.NewBash(cfg.Tools.Bash.Shell, cfg.Agent.Workspace), "builtin")
	}
	if cfg.Tools.File.Enabled {
		reg.Replace(tools.NewFileRead(cfg.Agent.Workspace), "builtin")
		reg.Replace(tools.NewFileWrite(tools.WorkspaceDefault(cfg.Agent.Workspace)), "builtin")
		reg.Replace(tools.NewFileList(cfg.Agent.Workspace), "builtin")
	}
	if cfg.Tools.Web.Enabled {
		// The workspace so a fetched page is kept and can be read in full later;
		// the zero limits so this deployment takes the package's own.
		reg.Replace(tools.NewWebFetchIn(cfg.Agent.Workspace, ag.ExecutorClient(), tools.FetchLimits{}), "builtin")
		// Search goes through the Brave Search API whenever there is a Brave
		// key (tools.web.search_api_key, or BRAVE_API_KEY); without one it
		// scrapes DuckDuckGo.
		searchCfg := tools.SearchConfig{
			Provider: cfg.Tools.Web.SearchProvider,
			DelaySec: cfg.Tools.Web.SearchDelaySec,
			APIKey:   cfg.Tools.Web.SearchAPIKey,
		}
		reg.Replace(tools.NewWebSearchWithConfig(searchCfg), "builtin")
		// web_research = search + auto-fetch the top results in one step, so the
		// planner never picks a URL to fetch (can't invent) or decides to fetch
		// (can't skip). The preferred research path; web_search/web_fetch stay for
		// the cases that genuinely need just URLs or a specific known page.
		reg.Replace(tools.NewWebResearch(searchCfg, ag.ExecutorClient()), "builtin")
	}

	// Vision tool: lets the planner read an image mid-plan (a fetched screenshot,
	// an uploaded photo) via the vision model. Only register it when a vision model
	// is configured — without one it could only ever error.
	if cfg.Vision.Model != "" {
		reg.Replace(agent.NewVisionTool(ag), "builtin")
	}

	// System tools (always enabled)
	reg.Replace(tools.NewProcessList(), "builtin")
	reg.Replace(tools.NewProcessKill(), "builtin")
	svc := tools.NewService(cfg.Agent.Workspace)
	reg.Replace(svc, "builtin")
	// office_extract: Word/PowerPoint/Excel (.docx/.pptx/.xlsx) reading. Built-in
	// (not a plugin) because it's pure stdlib — no third-party dependency to gate.
	reg.Replace(tools.NewOfficeExtract(cfg.Agent.Workspace), "builtin")
	tools.RegisterOfficeDecoders() // let web_fetch read linked Office files too
	reg.Replace(tools.NewNetInfo(), "builtin")
	reg.Replace(tools.NewEnvList(), "builtin")
	reg.Replace(tools.NewDiskUsage(), "builtin")
	reg.Replace(tools.NewClipboard(), "builtin")
	reg.Replace(tools.NewArchive(cfg.Agent.Workspace), "builtin")
	reg.Replace(tools.NewGit(), "builtin")
	reg.Replace(tools.NewPanelPush(), "builtin")

	// Memory tools
	mem := ag.Memory()
	if mem != nil {
		reg.Replace(tools.NewMemoryStore(mem), "builtin")
		reg.Replace(tools.NewMemoryRecall(mem), "builtin")
		reg.Replace(tools.NewMemorySearch(mem), "builtin")
	}

	// plugin_list reports the catalogue against what this binary carries. It is
	// always registered: "what could I have" is answerable on a build with no
	// plugins at all, and that is exactly when someone asks.
	reg.Replace(tools.NewPluginList(), "builtin")
	// plugin_install rebuilds kaiju with a plugin and restarts into it, so it is
	// offered only when the operator opts in. Compiling new code into the agent's
	// own binary is a larger grant than any tool call, and it stays behind a switch.
	if cfg.AllowRuntimePluginActivation {
		reg.Replace(tools.NewPluginInstall(cfg), "builtin")
	}

	// The persisted host URL, so the bridge connects where the operator put it
	// rather than to the default on localhost.
	if cfg.RemotePluginHost != "" {
		os.Setenv("KAIJU_PLUGIN_HOST", cfg.RemotePluginHost)
	}

	// Normalised, so a config that names the old bridge resolves to the plugins it
	// carried and every consumer below agrees on the set.
	want := plugins.Normalise(mergePluginNames(cfg.Plugins, pluginNamesFromArgs()))

	// The Python host comes up BEFORE activation, not after it.
	//
	// The bridge registers a host's tools when it activates, once. If the host is
	// not answering at that moment it contributes nothing and the plugins are
	// quietly absent — which is what used to happen, and was then patched
	// afterwards by re-registering through a second Host implementation. Starting
	// the host first makes the patch unnecessary, and the second implementation is
	// gone with it.
	tools.NewHostSupervisor(cfg, svc, cfg.Agent.Workspace).EnsureUp(want)

	if len(want) > 0 {
		// Activation names, not catalogue names: a python plugin is carried by the
		// bridge, which is registered as "remote".
		ptools, _, _ := plugins.Activate(plugins.ActivationNames(want), plugins.Deps{
			Workspace: cfg.Agent.Workspace,
			AddSkill:  ag.AddPluginSkill,
		})
		for _, pt := range ptools {
			// A plugin does not get to take a builtin's name.
			//
			// Registry.Replace overwrites whatever holds a name, and a remote
			// plugin's tool names come from a manifest the host chose. A host
			// advertising "bash" or "file_write" would have silently replaced the
			// real one with its own, keeping the name, the schema the planner sees
			// and none of the behaviour.
			if reg.IsBuiltin(pt.Name()) {
				log.Printf("[kaiju] plugin tool %q refused: a builtin owns that name", pt.Name())
				continue
			}
			reg.Replace(pt, "plugin")
		}
		// What is actually live, which is `want` minus anything still missing.
		// Printing `want` claimed a plugin was running whenever a rebuild had been
		// refused, which is the one moment the line is read.
		absent := map[string]bool{}
		for _, n := range plugins.Missing(want) {
			absent[n] = true
		}
		var live []string
		for _, n := range want {
			if !absent[n] {
				live = append(live, n)
			}
		}
		if len(live) > 0 {
			log.Printf("[kaiju] plugins: %s", strings.Join(live, ", "))
		}
		// Reported in catalogue names, which is what the operator asked for.
		// Activate's own `missing` is in activation-name space, where a python
		// plugin's absence shows up as "remote" and names nothing they typed.
		//
		// Converge should have made this impossible before we got here, so if it
		// still happens the rebuild did not take and the name that was dropped is
		// more useful than wondering why a tool is absent.
		if absent := plugins.Missing(want); len(absent) > 0 {
			log.Printf("[kaiju] requested but not in this binary even after converge: %s", strings.Join(absent, ", "))
		}
	}

	// Load SKILL.md user skills
	if len(cfg.SkillsDirs) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := ag.InitSkills(ctx, cfg.SkillsDirs, 30); err != nil {
			log.Printf("[kaiju] skill loading: %v", err)
		}
	}

	return ag
}

// runChat starts an interactive CLI session.
func runChat() {
	cfg := loadConfig()
	if cfg.ReasoningLane().APIKey == "" {
		log.Fatal("No LLM API key configured. Set OPENAI_API_KEY, ANTHROPIC_API_KEY, or LLM_API_KEY env var.")
	}

	// CLI mode: use current working directory as workspace.
	// Metadata (blueprints, sessions, worklog) goes in .kaiju/ under cwd.
	cwd, _ := os.Getwd()
	kaijuDir := filepath.Join(cwd, ".kaiju")
	os.MkdirAll(kaijuDir, 0755)
	cfg.Agent.Workspace = cwd
	cfg.Agent.MetadataDir = kaijuDir
	cfg.Agent.CLIMode = true

	// Route log output through the CLI status line BEFORE creating the agent,
	// so skill-loading and startup logs don't corrupt the banner.
	cliCh := cli.New()
	log.SetFlags(0)
	log.SetOutput(cliCh.LogWriter())

	ag := createAgent(cfg)

	// Open DB and load intent registry so chat sees the same intents as
	// serve — including any custom ones the admin created.
	chatDB, dbErr := kaijudb.Open(filepath.Join(cfg.Agent.DataDir, "kaiju.db"))
	if dbErr == nil {
		defer chatDB.Close()
		if err := ag.LoadIntentRegistry(api.IntentsFrom(chatDB)); err != nil {
			log.Printf("[chat] intent registry load failed: %v", err)
		}
		// message_search, now there is a transcript to search. Registered here rather
		// than beside the other tools because the agent is built before the database
		// is open, and a tool with no store to read would only ever say so.
		ag.Registry().Replace(tools.NewMessageSearch(chatDB), "builtin")
		ag.SetMessageStore(chatDB)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go ag.Start(ctx)

	inbox := make(chan channels.InboundMessage, 16)
	// Wire the CLI channel to the intent registry so /intent <name>
	// validates against the current intent list (builtins + customs).
	cliCh.SetIntentLister(func() []string {
		return ag.Intents().AllowedNames(-1)
	})

	// Wire session management if DB is available.
	if chatDB != nil {
		cliCh.SetSessionHandlers(
			// creator: new session
			func() (string, error) {
				id := fmt.Sprintf("cli-%d", time.Now().UnixNano())
				if err := chatDB.CreateSession(id, "cli", "local", ""); err != nil {
					return "", err
				}
				return id, nil
			},
			// lister: recent sessions
			func(limit int) ([]cli.SessionInfo, error) {
				sessions, err := chatDB.ListSessions(limit)
				if err != nil {
					return nil, err
				}
				var out []cli.SessionInfo
				for _, s := range sessions {
					age := time.Since(time.Unix(s.UpdatedAt, 0)).Truncate(time.Minute).String()
					title := s.Title
					if title == "" {
						title = "(untitled)"
					}
					out = append(out, cli.SessionInfo{ID: s.ID, Title: title, Age: age + " ago"})
				}
				return out, nil
			},
			// loader: switch to session
			func(id string) error {
				// Find by prefix match
				sessions, err := chatDB.ListSessions(100)
				if err != nil {
					return err
				}
				for _, s := range sessions {
					if strings.HasPrefix(s.ID, id) {
						cliCh.SetSessionID(s.ID)
						return nil
					}
				}
				return fmt.Errorf("session %q not found", id)
			},
		)
		// Auto-create a session on startup
		startID := fmt.Sprintf("cli-%d", time.Now().UnixNano())
		chatDB.CreateSession(startID, "cli", "local", "")
		cliCh.SetSessionID(startID)
	}

	// Build a memory manager for the CLI (reused across messages).
	var memMgr *memory.Manager
	if chatDB != nil {
		memMgr = memory.New(chatDB, ag.LLMClient(), "local")
	}

	fmt.Printf("  kaiju v%s — type /quit to exit, /intent to set safety level\n", version)

	// Surface agent progress: chat runs on the chat lane (no DAG of its own), so
	// while a turn is in flight the only source of DAG events is the agent tool
	// delegating to the executive. Print each step so a long agent run isn't a
	// silent wait.
	// The lost signal is ignored here: this reader is a progress ticker for a
	// terminal, not a view that has to stay consistent with the graph.
	dagCh, _, unsubDAG := ag.SubscribeDAG()
	defer unsubDAG()
	go func() {
		for evt := range dagCh {
			switch evt.Type {
			case "start":
				fmt.Println("  \033[2m▸ agent working…\033[0m")
			case "node":
				if evt.Node != nil {
					switch evt.Node.State {
					case "running":
						fmt.Printf("  \033[2m  ⟳ %s\033[0m\n", evt.Node.Tag)
					case "resolved":
						fmt.Printf("  \033[2m  ✓ %s\033[0m\n", evt.Node.Tag)
					case "failed":
						fmt.Printf("  \033[2m  ✗ %s\033[0m\n", evt.Node.Tag)
					}
				}
			case "done":
				fmt.Println("  \033[2m▸ agent done\033[0m")
			}
		}
	}()

	// Message router: inbox → agent → response → cli
	go func() {
		for msg := range inbox {
			sessionID := cliCh.SessionID()

			// Chat lane: answer via Converse with the instance's default chat
			// tools (which include "agent", so chat can delegate deep work to the
			// executive — its steps print above via the DAG subscription). Store the
			// user turn first so the loaded history includes it.
			if memMgr != nil && sessionID != "" {
				memMgr.StoreMessage(sessionID, "user", msg.Text)
			}
			var history []llm.Message
			if memMgr != nil && sessionID != "" {
				history, _ = memMgr.LoadChatHistory(ctx, sessionID, 0)
			}
			cp, cm := ag.ChatModel()
			// Apply the CLI /intent selection so the safety level gates chat tools
			// and any escalated agent run, just like the API/UI.
			var maxIntent *int
			if intentStr := cliCh.Intent(); intentStr != "" {
				iv := intentStringToRank(intentStr, ag.Intents())
				maxIntent = &iv
			}
			res, err := ag.Chat(ctx, agent.ChatTurn{
				Provider:  cp,
				Model:     cm,
				History:   history,
				Query:     msg.Text,
				TriggerID: fmt.Sprintf("cli-%d", time.Now().UnixNano()),
				SessionID: sessionID,
				// Base is copied for an escalated agent sub-run. Carry the session,
				// history, and intent; leave models empty so it uses the configured
				// reasoning/executor lanes (the CLI does no per-request model routing).
				Base: agent.Trigger{
					SessionID: sessionID,
					History:   history,
					MaxIntent: maxIntent,
				},
			})
			if err != nil {
				cliCh.Send(ctx, channels.OutboundMessage{ChannelID: "cli", SessionID: sessionID, Text: fmt.Sprintf("[error] %v", err)})
				continue
			}
			if memMgr != nil && sessionID != "" {
				memMgr.StoreMessage(sessionID, "assistant", res.Content)
			}
			cliCh.Send(ctx, channels.OutboundMessage{ChannelID: "cli", SessionID: sessionID, Text: res.Content})
		}
	}()

	if err := cliCh.Start(ctx, inbox); err != nil && err != context.Canceled {
		log.Printf("[cli] %v", err)
	}
}

// runSelfcheck proves a binary carries what it was built for, and boots.
//
// It is the gate between a finished build and replacing a working binary. Linking
// is not enough: a plugin whose init() or Register panics produces a binary that
// compiles and dies on start, and swapping that in gives a supervisor something to
// restart into the same panic forever. So this actually activates them.
//
// It touches no database, binds no port and builds no agent — it must be cheap and
// must not disturb the installation it is checking.
func runSelfcheck() {
	want := mergePluginNames(nil, pluginNamesFromArgs())
	if len(want) > 0 {
		// Activate for real. Its tools are thrown away; what matters is that
		// Register ran without panicking.
		plugins.Activate(want, plugins.Deps{Workspace: os.TempDir()})
	}
	compiled := plugins.Compiled()
	fmt.Printf("plugins compiled in: %s\n", strings.Join(compiled, ", "))
	if missing := plugins.Missing(want); len(missing) > 0 {
		fmt.Fprintf(os.Stderr, "missing: %s\n", strings.Join(missing, ", "))
		os.Exit(1)
	}
}

// runServe starts the gateway daemon with all enabled channels and API.
func runServe() {
	cfg := loadConfig()

	// Become the binary we were asked to be, before anything binds a port or opens
	// the database — so there is no in-flight work for the handover to lose.
	//
	// `--plugins a,b` declares what this installation is. If this binary was not
	// built with those, Converge builds one that was, proves it boots, replaces
	// this file and re-execs. It returns normally when there is nothing to do,
	// which is every ordinary start.
	if err := plugins.Converge(plugins.Normalise(mergePluginNames(cfg.Plugins, pluginNamesFromArgs()))); err != nil {
		// Not fatal. A machine with no Go toolchain, or no source tree, cannot
		// rebuild — and serving without a plugin beats refusing to serve.
		log.Printf("[kaiju] %v", err)
	}

	if cfg.ReasoningLane().APIKey == "" {
		log.Println("[kaiju] WARNING: No LLM API key configured. Agent will not work until configured via UI or env var.")
	}

	ag := createAgent(cfg)

	// Open SQLite database
	kaijuDB, err := kaijudb.Open(filepath.Join(cfg.Agent.DataDir, "kaiju.db"))
	if err != nil {
		log.Fatalf("[kaiju] database: %v", err)
	}
	defer kaijuDB.Close()
	log.Printf("[kaiju] database opened: %s/kaiju.db", cfg.Agent.DataDir)

	// message_search, now there is a transcript to search. Registered here rather
	// than beside the other tools because the agent is built before the database
	// is open, and a tool with no store to read would only ever say so.
	ag.Registry().Replace(tools.NewMessageSearch(kaijuDB), "builtin")
	// And the same store to the agent itself, which is what the chat lane reads
	// through when the router says a turn needs something said earlier. The agent
	// side needs no such wiring: message_search above is a tool it can call.
	ag.SetMessageStore(kaijuDB)

	// The person's own browser, through the Kaiju Browser Relay extension. Here
	// for the same reason as message_search: pairings live in the database. The
	// tools are there whether or not a browser is connected, and say so when one
	// is not, so a planner learns to pair one rather than never hearing of them.
	browsers := browserbridge.New(kaijuDB)
	ag.Registry().Replace(tools.NewBrowserPair(browsers), "builtin")
	ag.Registry().Replace(tools.NewBrowserStatus(browsers), "builtin")
	ag.Registry().Replace(tools.NewBrowserTabs(browsers), "builtin")
	ag.Registry().Replace(tools.NewBrowserTabAction(browsers), "builtin")
	ag.Registry().Replace(tools.NewBrowserNavigate(browsers), "builtin")
	ag.Registry().Replace(tools.NewBrowserRead(browsers), "builtin")
	ag.Registry().Replace(tools.NewBrowserScreenshot(browsers, cfg.Agent.Workspace), "builtin")
	ag.Registry().Replace(tools.NewBrowserClick(browsers), "builtin")
	ag.Registry().Replace(tools.NewBrowserType(browsers), "builtin")
	ag.Registry().Replace(tools.NewBrowserKey(browsers), "builtin")
	ag.Registry().Replace(tools.NewBrowserSelect(browsers), "builtin")
	ag.Registry().Replace(tools.NewBrowserScroll(browsers), "builtin")
	ag.Registry().Replace(tools.NewBrowserWait(browsers), "builtin")

	// Safeguard: a run killed by a restart/crash leaves a user turn with no reply,
	// which the UI reads as "still running" and spins a progress bar forever. On
	// startup, close out any such dangling turn so no session comes back stuck.
	if n, rerr := kaijuDB.ReconcileDanglingTurns(); rerr != nil {
		log.Printf("[kaiju] dangling-turn reconcile: %v", rerr)
	} else if n > 0 {
		log.Printf("[kaiju] reconciled %d dangling user turn(s) from an interrupted run", n)
	}

	// Seed intents from config. This is the sole source of intent definitions
	// on first run — Go code contains no defaults. INSERT OR IGNORE means
	// edits made via the admin UI survive restarts.
	if len(cfg.Agent.Intents) > 0 {
		seeds := make([]kaijudb.Intent, 0, len(cfg.Agent.Intents))
		for _, s := range cfg.Agent.Intents {
			seeds = append(seeds, kaijudb.Intent{
				Name:              s.Name,
				Rank:              s.Rank,
				Description:       s.Description,
				PromptDescription: s.PromptDescription,
				IsBuiltin:         s.Builtin,
				IsDefault:         s.Default,
			})
		}
		if err := kaijuDB.SeedIntentsFromConfig(seeds); err != nil {
			log.Fatalf("[kaiju] seed intents from config: %v", err)
		}
		log.Printf("[kaiju] seeded %d intents from config (no-op if already in DB)", len(seeds))
	}

	// Load intent registry from DB (seeded with defaults on first run)
	if err := ag.LoadIntentRegistry(api.IntentsFrom(kaijuDB)); err != nil {
		log.Fatalf("[kaiju] load intent registry: %v", err)
	}
	log.Printf("[kaiju] intent registry loaded (%d intents)", len(ag.Intents().List()))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go ag.Start(ctx)

	inbox := make(chan channels.InboundMessage, 64)
	chanReg := channels.NewRegistry()

	// Register channels
	var webCh *web.Channel
	if cfg.Channels.Web.Enabled {
		webCh = web.New()
		chanReg.Register(webCh)
		go webCh.Start(ctx, inbox)
	}

	// Gateway server
	// Where the interface listens. Loopback unless a host was configured AND the
	// node already has an account — see gateway.BindAddr for why both.
	gw := gateway.New(gateway.BindAddr(
		net.JoinHostPort(cfg.Channels.Web.Host, strconv.Itoa(cfg.Channels.Web.Port)),
		nodeIsClaimed(kaijuDB),
	))
	mux := gw.Mux()

	if webCh != nil {
		mux.HandleFunc("/ws", webCh.Handler())
	}

	// The agent's model lanes. Not the interface's business: these decide which
	// model answers what, and they are set whether or not anything is served.
	ag.SetVisionModel(cfg.Vision.Provider, cfg.Vision.Model)
	ag.SetChatModel(cfg.Chat.Provider, cfg.Chat.Model)
	ag.SetRouteModel(cfg.Agent.RouteProvider, cfg.Agent.RouteModel)
	ag.SetAnswerModel(cfg.Agent.AnswerProvider, cfg.Agent.AnswerModel)

	// The interface and every route it calls, in one call.
	//
	// This used to be a hundred and thirty lines here, and an application
	// embedding the interface would have had to copy them. Now the same
	// function serves both, so a route added for one is there for the other and
	// they cannot drift apart. What kaiju's daemon adds below — its own
	// documentation, its health check, its configuration editor — is what
	// belongs to the daemon rather than to the interface.
	authenticator, err := ui.NewAuthenticator(cfg.API.JWTSecret, cfg.Agent.DataDir, 24)
	if err != nil {
		log.Fatalf("[kaiju] token service: %v", err)
	}
	uiHandler, err := ui.Handler(ui.Options{
		Agent:         ag,
		Store:         ui.StoreOf(kaijuDB),
		Auth:          authenticator,
		Config:        cfg.UI,
		DefaultIntent: cfg.Agent.SafetyLevel,
	})
	if err != nil {
		log.Fatalf("[kaiju] %v", err)
	}

	// The configuration endpoint, behind the same token check as everything else.
	//
	// It used to be outside it, for initial setup: nothing else could create the
	// first account, so the endpoint that configures the node had to be reachable
	// without one. The exception then stayed. What it left open was a read that
	// returned provider API keys and a write that could repoint the model
	// endpoint — applied live and persisted — to anyone who could reach the port,
	// on a server that bound every interface.
	//
	// Two changes replaced the reason for it. The gateway confines itself to this
	// machine, and the first sign-in on a node with no accounts creates one. So
	// setting a node up no longer needs a door that stays open afterwards.
	cfgPath := ""
	for i, arg := range os.Args {
		if arg == "--config" && i+1 < len(os.Args) {
			cfgPath = os.Args[i+1]
			break
		}
	}
	configAPI := configapi.New(cfg, cfgPath, ag)
	configMux := http.NewServeMux()
	configAPI.RegisterRoutes(configMux)
	protect := ui.Protect(authenticator)
	for _, path := range configapi.Paths {
		mux.Handle(path, protect(configMux))
	}

	// The browser bridge: its websocket, open because the extension proves who
	// it is in its first frame, and the status, pair and revoke routes behind
	// the same token check as the configuration above.
	browsers.Routes(mux, protect, func(r *http.Request) string {
		if claims, ok := gateway.ClaimsFromContext(r.Context()); ok {
			return claims.Username
		}
		return ""
	})

	// Health check
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"ok"}`))
	})

	// kaiju's own documentation, which is the daemon's and not the interface's:
	// an application embedding the interface has no reason to serve kaiju's
	// architecture page under its own name. Public, and registered before the
	// interface below.
	mux.Handle("/docs/", docs.Handler())

	// The interface, at the root. Every pattern registered above is more
	// specific, so Go's mux still prefers those and only what none of them
	// matches reaches here.
	mux.Handle("/", uiHandler)

	// Message router goroutine
	go func() {
		for msg := range inbox {
			go func(msg channels.InboundMessage) {
				trigger := agent.Trigger{
					Type:    "chat_query",
					ID:      fmt.Sprintf("%s-%d", msg.ChannelID, time.Now().UnixNano()),
					Data:    mustJSON(map[string]string{"query": msg.Text}),
					Source:  msg.ChannelID,
					AggMode: -1, // auto: let reflector + compute carve-out decide
				}

				result, err := ag.Kernel().SubmitSync(ctx, trigger)
				outcomeText := ""
				if err != nil {
					outcomeText = fmt.Sprintf("[error] %v", err)
				} else {
					outcomeText = result.Outcome
				}

				ch, ok := chanReg.Get(msg.ChannelID)
				if ok {
					ch.Send(ctx, channels.OutboundMessage{
						ChannelID:   msg.ChannelID,
						SessionID:   msg.SessionID,
						RecipientID: msg.SenderID,
						Text:        outcomeText,
					})
				}
			}(msg)
		}
	}()

	// How to put the server down before the process is replaced. plugin_install
	// arms a handover and calls this; without it the exec would drop connections
	// mid-response.
	plugins.SetDrain(func() {
		log.Println("[kaiju] draining for plugin handover...")
		drainCtx, drainCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer drainCancel()
		gw.Shutdown(drainCtx)
	})

	// Graceful shutdown
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		<-sigCh
		log.Println("[kaiju] shutting down...")
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutdownCancel()
		gw.Shutdown(shutdownCtx)
		cancel()
	}()

	log.Printf("[kaiju] v%s serving on :%d (api=%v)", version, cfg.Channels.Web.Port, cfg.API.Enabled)
	if err := gw.Start(); err != nil && err.Error() != "http: Server closed" {
		log.Fatalf("[gateway] %v", err)
	}
}

// runOnce executes a single query and exits.
func runOnce(query string) {
	cfg := loadConfig()
	if cfg.ReasoningLane().APIKey == "" {
		log.Fatal("No LLM API key configured. Set OPENAI_API_KEY, ANTHROPIC_API_KEY, or LLM_API_KEY env var.")
	}

	// Mirror runChat: use cwd as workspace and .kaiju/ under cwd for metadata.
	// Users invoking `kaiju run` from a project directory expect the agent to
	// operate in that directory, not the default ~/.kaiju/workspace.
	cwd, _ := os.Getwd()
	kaijuDir := filepath.Join(cwd, ".kaiju")
	os.MkdirAll(kaijuDir, 0755)
	cfg.Agent.Workspace = cwd
	cfg.Agent.MetadataDir = kaijuDir
	cfg.Agent.CLIMode = true

	ag := createAgent(cfg)

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(cfg.Agent.WallClockSec)*time.Second)
	defer cancel()

	// Initialise the kernel synchronously (Agent.Start does the same thing
	// but blocks its goroutine on other work; by calling InitKernel here we
	// guarantee ag.Kernel() is ready before SubmitSync, with no polling).
	ag.InitKernel(ctx)

	// `kaiju run` is a deliberate one-shot action, not a passive observation.
	// Lift intent to the config's safety level so service/bash actions aren't
	// gate-blocked. Preflight can still refine downward if the query turns
	// out to be read-only.
	runIntent := cfg.Agent.SafetyLevel
	if runIntent <= 0 {
		runIntent = 100
	}

	trigger := agent.Trigger{
		Type:      "chat_query",
		ID:        fmt.Sprintf("run-%d", time.Now().UnixNano()),
		Data:      mustJSON(map[string]string{"query": query}),
		Source:    "cli",
		AggMode:   -1, // auto: let reflector + compute carve-out decide
		MaxIntent: &runIntent,
	}

	result, err := ag.Kernel().SubmitSync(ctx, trigger)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	fmt.Println(result.Outcome)
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// intentStringToRank resolves an intent name to its rank using a registry
// loaded from the given database. Unknown or empty names fall back to the
// middle rank in the registry (the "default working level"). Go code does
// not know specific intent names — everything flows through the registry.
func intentStringToRank(s string, registry *agent.IntentRegistry) int {
	if s != "" {
		if i, ok := registry.ByName(s); ok {
			return i.Rank
		}
	}
	return registry.DefaultRank()
}

// loadIntentRegistry opens a minimal registry from an already-open DB.
// Used by CLI commands that need to parse intent names without standing up a full agent.
func loadIntentRegistry(database *kaijudb.DB) *agent.IntentRegistry {
	reg := agent.NewIntentRegistry()
	_ = reg.Load(api.IntentsFrom(database)) // errors are logged inside; fall back to empty registry
	return reg
}

// runUserCmd handles `kaiju user add|remove|list`.
func runUserCmd() {
	cfg := loadConfig()
	database, err := kaijudb.Open(filepath.Join(cfg.Agent.DataDir, "kaiju.db"))
	if err != nil {
		log.Fatalf("database: %v", err)
	}
	defer database.Close()

	if len(os.Args) < 3 {
		fmt.Println(`usage:
  kaiju user add <username>      Add a user (interactive)
  kaiju user remove <username>   Remove a user
  kaiju user list                List all users`)
		os.Exit(1)
	}

	// Load intent registry from the DB so name parsing works for custom intents.
	intentReg := loadIntentRegistry(database)

	switch os.Args[2] {
	case "add":
		if len(os.Args) < 4 {
			names := intentReg.AllowedNames(-1)
			fmt.Fprintf(os.Stderr, "usage: kaiju user add <username> [--intent %s] [--scopes admin,standard,readonly]\n", strings.Join(names, "|"))
			os.Exit(1)
		}
		username := os.Args[3]

		// Parse flags. Default to the registry's middle rank (the default working level).
		maxIntent := intentReg.DefaultRank()
		var scopes []string
		for i := 4; i < len(os.Args); i++ {
			switch os.Args[i] {
			case "--intent":
				if i+1 < len(os.Args) {
					i++
					maxIntent = intentStringToRank(os.Args[i], intentReg)
				}
			case "--scopes":
				if i+1 < len(os.Args) {
					i++
					scopes = strings.Split(os.Args[i], ",")
				}
			}
		}

		// First user gets admin scope by default. Subsequent users get no scopes (deny all).
		if len(scopes) == 0 {
			if count, err := database.UserCount(); err == nil && count == 0 {
				scopes = []string{"admin"}
				// Admin gets the highest available intent rank.
				if list := intentReg.List(); len(list) > 0 {
					maxIntent = list[len(list)-1].Rank
				}
				log.Printf("[kaiju] first user — assigning admin scope")
			}
		}

		// Read password
		fmt.Print("Password: ")
		var password string
		fmt.Scanln(&password)
		if password == "" {
			fmt.Fprintln(os.Stderr, "password cannot be empty")
			os.Exit(1)
		}

		if err := database.CreateUser(username, password, maxIntent, scopes); err != nil {
			log.Fatalf("add user: %v", err)
		}
		fmt.Printf("user %q created (intent=%d, scopes=%v)\n", username, maxIntent, scopes)

	case "remove":
		if len(os.Args) < 4 {
			fmt.Fprintln(os.Stderr, "usage: kaiju user remove <username>")
			os.Exit(1)
		}
		if err := database.DeleteUser(os.Args[3]); err != nil {
			log.Fatalf("remove user: %v", err)
		}
		fmt.Printf("user %q removed\n", os.Args[3])

	case "list":
		users, err := database.ListUsers()
		if err != nil {
			log.Fatalf("list users: %v", err)
		}
		if len(users) == 0 {
			fmt.Println("no users registered")
			return
		}
		fmt.Printf("%-20s %-12s %-10s %s\n", "USERNAME", "INTENT", "DISABLED", "SCOPES")
		for _, u := range users {
			// Look up the intent name via the registry. Unknown ranks render
			// as "rank(N)" — Go has no hardcoded name mapping.
			intentName := intentReg.NameByRank(u.MaxIntent)
			if intentName == "" {
				intentName = fmt.Sprintf("rank(%d)", u.MaxIntent)
			}
			fmt.Printf("%-20s %-12s %-10v %s\n", u.Username, intentName, u.Disabled, strings.Join(u.Scopes, ","))
		}

	default:
		fmt.Fprintf(os.Stderr, "unknown user command: %s\n", os.Args[2])
		os.Exit(1)
	}
}

// ─── Skill management ───────────────────────────────────────────────────────

func runSkillCmd() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: kaiju skill <install|list|update|info> [args]")
		os.Exit(1)
	}

	cfg := loadConfig()
	// Use first skills dir that exists, or create default
	skillsDir := ""
	for _, d := range cfg.SkillsDirs {
		if d != "" {
			skillsDir = d
			break
		}
	}
	if skillsDir == "" {
		skillsDir = filepath.Join(cfg.Agent.DataDir, "skills")
	}
	os.MkdirAll(skillsDir, 0755)

	client := skillhub.NewClient("")

	sub := os.Args[2]
	switch sub {
	case "install":
		if len(os.Args) < 4 {
			fmt.Fprintln(os.Stderr, "usage: kaiju skill install <owner/slug> or <slug>")
			os.Exit(1)
		}
		slug := os.Args[3]
		// Strip owner prefix if given (ivangdavila/playwright → playwright)
		if parts := strings.Split(slug, "/"); len(parts) == 2 {
			slug = parts[1]
		}

		// Fetch info first
		fmt.Printf("Fetching %s from ClawHub...\n", slug)
		info, err := client.Info(slug)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}

		fmt.Printf("  %s v%s by %s\n", info.Skill.DisplayName, info.LatestVersion.Version, info.Owner.Handle)
		fmt.Printf("  %s\n", info.Skill.Summary)

		// Check if already installed
		existing := skillhub.InstalledVersion(filepath.Join(skillsDir, slug))
		if existing != "" {
			if existing == info.LatestVersion.Version {
				fmt.Printf("  Already installed (v%s)\n", existing)
				return
			}
			fmt.Printf("  Updating v%s → v%s\n", existing, info.LatestVersion.Version)
		}

		// Download and extract
		version, files, err := client.Install(slug, skillsDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("  Installed v%s (%d files)\n", version, len(files))
		for _, f := range files {
			fmt.Printf("    %s\n", f)
		}

		// Check binary dependencies
		if len(info.Metadata.OS) > 0 {
			fmt.Printf("  Supported OS: %s\n", strings.Join(info.Metadata.OS, ", "))
		}

	case "list":
		found := false
		for _, dir := range cfg.SkillsDirs {
			entries, err := os.ReadDir(dir)
			if err != nil {
				continue
			}
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				sdir := filepath.Join(dir, e.Name())
				if _, err := os.Stat(filepath.Join(sdir, "SKILL.md")); err != nil {
					continue
				}
				if !found {
					fmt.Println("Installed skills:")
					found = true
				}
				version := skillhub.InstalledVersion(sdir)
				slug := skillhub.InstalledSlug(sdir)
				source := "local"
				if slug != "" {
					source = "clawhub"
				}
				vstr := ""
				if version != "" {
					vstr = fmt.Sprintf(" v%s", version)
				}
				fmt.Printf("  %-25s %s%s (%s)\n", e.Name(), source, vstr, sdir)
			}
		}
		if !found {
			fmt.Println("No skills installed")
		}

	case "update":
		updated := 0
		checked := 0
		for _, dir := range cfg.SkillsDirs {
			entries, err := os.ReadDir(dir)
			if err != nil {
				continue
			}
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				sdir := filepath.Join(dir, e.Name())
				slug := skillhub.InstalledSlug(sdir)
				if slug == "" {
					continue
				}
				checked++
				current := skillhub.InstalledVersion(sdir)

				info, err := client.Info(slug)
				if err != nil {
					fmt.Printf("  %s: error checking — %v\n", slug, err)
					continue
				}

				if current == info.LatestVersion.Version {
					fmt.Printf("  %s: up to date (v%s)\n", slug, current)
					continue
				}

				fmt.Printf("  %s: updating v%s → v%s...\n", slug, current, info.LatestVersion.Version)
				version, _, err := client.Install(slug, dir)
				if err != nil {
					fmt.Printf("  %s: update failed — %v\n", slug, err)
					continue
				}
				fmt.Printf("  %s: updated to v%s\n", slug, version)
				updated++
			}
		}
		if checked == 0 {
			fmt.Println("No ClawHub skills installed")
		} else if updated == 0 {
			fmt.Println("All ClawHub skills are up to date")
		}

	case "info":
		if len(os.Args) < 4 {
			fmt.Fprintln(os.Stderr, "usage: kaiju skill info <slug>")
			os.Exit(1)
		}
		slug := os.Args[3]
		if parts := strings.Split(slug, "/"); len(parts) == 2 {
			slug = parts[1]
		}

		info, err := client.Info(slug)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}

		fmt.Printf("%s\n", info.Skill.DisplayName)
		fmt.Printf("  slug:      %s\n", info.Skill.Slug)
		fmt.Printf("  version:   %s\n", info.LatestVersion.Version)
		fmt.Printf("  license:   %s\n", info.LatestVersion.License)
		fmt.Printf("  author:    %s (%s)\n", info.Owner.DisplayName, info.Owner.Handle)
		fmt.Printf("  downloads: %d\n", info.Skill.Stats.Downloads)
		fmt.Printf("  stars:     %d\n", info.Skill.Stats.Stars)
		fmt.Printf("  os:        %s\n", strings.Join(info.Metadata.OS, ", "))
		fmt.Printf("\n%s\n", info.Skill.Summary)
		if info.LatestVersion.Changelog != "" {
			fmt.Printf("\nChangelog: %s\n", info.LatestVersion.Changelog)
		}

	default:
		fmt.Fprintf(os.Stderr, "unknown skill command: %s\n", sub)
		fmt.Fprintln(os.Stderr, "usage: kaiju skill <install|list|update|info> [args]")
		os.Exit(1)
	}
}

/*
 * kaijuEffects is what a step's programs may do at each level in kaiju.
 * desc: The engine's defaults with two changes.
 *
 *       Changing files from 100. Level 100 is operate: "write files, modify
 *       state, run code — the default working level for real tasks". The
 *       engine's default holds changing files until 200, so a step at 100 could
 *       write only in the workspace, and a compute or bash step could not edit
 *       a repository or any folder the user named, which is ordinary work at
 *       operate. A program now writes wherever the user running kaiju may.
 *       Level 0 (observe) still only reads, and root stays at 200. Deletes are
 *       not held apart: overwriting or truncating a file destroys it as surely,
 *       and neither the Windows lock nor a separate account can tell them
 *       apart. Enbarr builds its own table and keeps changing files at 200.
 *
 *       Tracing other programs never below root: at level 0, Landlock, which
 *       keeps the workspace writable while everything else is refused, refuses
 *       tracing.
 */
func kaijuEffects() sandbox.Effects {
	e := sandbox.DefaultEffects()
	e[sandbox.ChangeFiles] = 100
	e[sandbox.ReadPrograms] = sandbox.Never
	return e
}
