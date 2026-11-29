package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Compdeep/kaiju/agent"
	"github.com/Compdeep/kaiju/ui"
)

/*
 * Config holds the full kaiju configuration.
 * desc: Top-level struct aggregating LLM, executor, agent, channels, API, tools, and skills directory settings.
 */
type Config struct {
	LLM      LLMConfig      `json:"llm"`
	Executor ExecutorConfig `json:"executor"`
	// Vision is the model that answers questions about attached images directly
	// (bypassing the planner/tools) — so a tool-less vision model works, and
	// image attachments always route to a capable model regardless of the
	// reasoning model. Empty ⇒ no dedicated lane (images fall back to the
	// reasoning model if it supports vision).
	Vision VisionConfig `json:"vision,omitempty"`
	// Chat is a direct-completion lane (no planner/tools) for plain conversation
	// and non-tool-calling models (roleplay fine-tunes). Empty ⇒ reasoning model.
	Chat ChatConfig `json:"chat,omitempty"`
	// Providers is the credential catalog for per-request model routing. Each
	// entry is a named provider (openai, anthropic, openrouter, selfhosted, …)
	// holding the endpoint + key. The host selects a provider +
	// model per request; kaiju resolves the name to the keyed client here. The
	// KEYS live only here — callers never supply a key, only a selection.
	Providers map[string]ProviderConfig `json:"providers,omitempty"`
	Agent     AgentConfig               `json:"agent"`
	// UI is what the web interface is told about itself: the brand it wears,
	// the colour tokens it overrides, and which of its optional parts exist.
	// Default() switches every section on, because kaiju's own interface is the
	// whole one; a config file naming a section turns that one off. See the
	// ui package for why the sections default the other way for an application
	// that supplies nothing at all.
	UI         ui.Config      `json:"ui,omitempty"`
	Channels   ChannelsConfig `json:"channels"`
	API        APIConfig      `json:"api"`
	Tools      ToolsConfig    `json:"tools"`
	SkillsDirs []string       `json:"skills_dirs"`
	// Plugins names the plugins this installation should have (e.g. ["pdf"]). It is
	// a declaration, not a request: a name here that the binary was not built with
	// makes it rebuild itself at startup to include it. The --plugins flag unions
	// with this. See internal/plugins/converge.go.
	Plugins []string `json:"plugins,omitempty"`
	// AllowRuntimePluginActivation lets the plugin_install tool rebuild kaiju with
	// a new plugin and restart into it. Off by default — the embedding host opts
	// in. When off, plugin_install is not registered at all, and plugins are set by
	// config or the command line only.
	//
	// The JSON key is unchanged so existing configs keep working, and it still
	// answers the same question: may a run extend the agent for itself.
	AllowRuntimePluginActivation bool `json:"allow_runtime_plugin_activation,omitempty"`
	// RemotePluginHost is the base URL of the out-of-process plugin host the
	// `remote` bridge connects to (e.g. http://127.0.0.1:8091). Set via the
	// plugin_option tool; exported to KAIJU_PLUGIN_HOST for the bridge at startup
	// and on enable, so a user can point kaiju at the host from chat.
	RemotePluginHost string `json:"remote_plugin_host,omitempty"`
	// RemotePluginStart overrides the shell command used to LAUNCH the remote plugin
	// host when it isn't already running ({port} is substituted). Empty ⇒ use the
	// catalog default. Enabling a capability runs this so it "just works" without a
	// separate manual start.
	RemotePluginStart string `json:"remote_plugin_start,omitempty"`

	path string // source file path (set by Load); used to persist runtime changes
}

/*
 * ProviderConfig holds the credentials for one routable provider.
 * desc: Endpoint + key for a named provider. Type is the wire protocol
 *       ("openai" default, or "anthropic"); it defaults to the map key when
 *       empty, so "selfhosted" (an OpenAI-compatible endpoint) should set
 *       Type:"openai" while pointing Endpoint at the private host.
 */
type ProviderConfig struct {
	Type     string `json:"type,omitempty"` // wire protocol: "openai" (default) | "anthropic"
	Endpoint string `json:"endpoint"`
	APIKey   string `json:"api_key"`
}

/*
 * LLMConfig configures the reasoning model (planner, aggregator, classifier).
 * desc: Holds provider, endpoint, API key, model name, temperature, and max tokens for the primary LLM.
 */
type LLMConfig struct {
	Provider    string  `json:"provider"`
	Endpoint    string  `json:"endpoint"`
	APIKey      string  `json:"api_key"`
	Model       string  `json:"model"`
	Temperature float64 `json:"temperature"`
	MaxTokens   int     `json:"max_tokens"`
	// Reasoning switches this lane's thinking on or off explicitly: "on", "off",
	// or empty for whatever the model does by default.
	//
	// This lane is the only one that asks. The router and the executor force a
	// small tool call and send reasoning off whatever is configured, because
	// reasoning there consumes the budget the call was to fill; answer and chat
	// take the model's default and are better for it. Here the planning IS the
	// budget, so which way it goes is a judgement about this deployment: a run
	// that plans better against one that finishes sooner.
	//
	// Empty is the default because a model's own default is a considered choice
	// by the people who trained it, and because it keeps every existing config
	// file behaving exactly as it did.
	//
	// Always present in a GET, never omitempty: a caller reading this config to
	// discover what the build supports cannot tell a key that is absent because
	// the feature does not exist from one absent because it is at its default.
	// Empty IS the default, and saying so is the point.
	Reasoning string `json:"reasoning"`
	// ReasoningEffort is how hard to think WHEN thinking: minimal, low, medium,
	// high, xhigh or max, or empty to say nothing. A different question from
	// Reasoning, which is whether to think at all.
	//
	// Never omitempty, for the reason Reasoning is not: a client cannot tell a
	// daemon too old to know the field from one where it is at its default.
	ReasoningEffort string `json:"reasoning_effort"`
}

/*
 * ExecutorConfig configures the executor model (reflection, observer, micro-planner, compactor).
 * desc: Optional secondary model config; falls back to the reasoning model if empty.
 */
type ExecutorConfig struct {
	Provider string `json:"provider,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
	APIKey   string `json:"api_key,omitempty"` // defaults to its provider's key — see ExecutorLane
	Model    string `json:"model,omitempty"`
}

/*
 * VisionConfig configures the vision lane — the model that answers questions
 * about attached images via a direct completion. Provider is a name from the
 * providers block; the key stays there.
 */
type VisionConfig struct {
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
}

/*
 * ChatConfig configures the chat lane — a direct completion with NO planner/DAG/
 * tools, for plain conversation and models that can't tool-call (roleplay
 * fine-tunes, etc.). Empty ⇒ same as the reasoning model.
 */
type ChatConfig struct {
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	// Tools is the default chat-lane tool allowlist, used when a request sends no
	// chat_tools of its own. Empty ⇒ pure chat. Include "agent" to let chat
	// delegate deep, multi-step work to the full executive.
	Tools []string `json:"tools,omitempty"`
}

/*
 * AgentConfig configures the agent's DAG execution parameters and resource limits.
 * desc: Controls DAG mode, node/call limits, rate limiting, safety level, data directory, and workspace path.
 */
type AgentConfig struct {
	DAGEnabled        bool   `json:"dag_enabled"`
	DAGMode           string `json:"dag_mode"`
	MaxNodes          int    `json:"max_nodes"`
	MaxPerSkill       int    `json:"max_per_skill"`
	MaxLLMCalls       int    `json:"max_llm_calls"`
	MaxObserverCalls  int    `json:"max_observer_calls"`
	BatchSize         int    `json:"batch_size"`
	MaxInvestigations int    `json:"max_investigations"`
	MaxReplans        int    `json:"max_replans"`
	MaxConcurrent     int    `json:"max_concurrent"` // scheduler worker-pool size (concurrent investigations); 0 => default (3)
	DisableCoding     bool   `json:"disable_coding"` // true = refuse deep compute (codebase building); enterprise deployments set this
	ExecutionMode     string `json:"execution_mode"` // "chat", "auto" (default) or "agent"
	// RouteProvider/RouteModel pin the model for the cheap chat-vs-investigate
	// routing decision (preflight). Empty ⇒ the executor lane. A small capable
	// model here makes the run-the-agent decision reliable without making every
	// background call pricier. Overridable via config, the config API, or the CLI.
	RouteProvider string `json:"route_provider,omitempty"`
	RouteModel    string `json:"route_model,omitempty"`
	// AnswerProvider/AnswerModel pin the model that writes the final answer — the
	// aggregator + chat lane, i.e. "the AI" the user hears. Empty ⇒ the reasoning
	// lane. It does open-ended generation (no tool calls), so a thinking model is
	// fine here, unlike the planner/executor/router lanes.
	AnswerProvider string `json:"answer_provider,omitempty"`
	AnswerModel    string `json:"answer_model,omitempty"`
	// AggregatorReasoning is whether the aggregator thinks before it writes the
	// final answer: "on", "off", or empty for the lane's own rule. Read at
	// start-up; not on the settings page.
	AggregatorReasoning string `json:"aggregator_reasoning,omitempty"`

	// DirectAnswerAsChat is whether a turn the planner answers without running
	// anything is written by the chat lane instead of re-voiced by the
	// aggregator (agent.Config.DirectAnswerAsChat). Unset is on for this
	// server; false keeps the aggregator.
	DirectAnswerAsChat *bool `json:"direct_answer_as_chat,omitempty"`

	WallClockSec int    `json:"wall_clock_sec"`
	MaxTurns     int    `json:"max_turns"`
	RateLimit    int    `json:"rate_limit"`
	SafetyLevel  int    `json:"safety_level"`
	DataDir      string `json:"data_dir"`
	Workspace    string `json:"workspace"`
	MetadataDir  string `json:"-"` // set at runtime — .kaiju/ in CLI, same as workspace in web
	CLIMode      bool   `json:"-"` // set at runtime, not from config file
	// ClassifierEnabled controls the pre-plan preflight LLM call that selects
	// skill guidance, infers intent, routes chat/meta queries, and hints
	// required tool categories. Default true — disabling degrades behavior
	// (no skill guidance, no chat short-circuit) and is only useful for tests.
	ClassifierEnabled *bool `json:"classifier_enabled,omitempty"`
	// Intents optionally seeds the intent registry on first run. After the
	// DB has any intents rows, this is ignored — the DB is authoritative.
	// Admins can edit via the UI after first startup.
	Intents    []IntentSeed `json:"intents,omitempty"`
	Embeddings EmbedConfig  `json:"embeddings"`
}

/*
 * IntentSeed is a single intent definition in the config file.
 * desc: Used to bootstrap the intents table on first run. The config file
 *       is the sole source of truth for intent names and ranks — Go code
 *       never hardcodes specific intent names. Defaults live in Default()
 *       and can be fully replaced by user config.
 */
type IntentSeed struct {
	Name              string `json:"name"`
	Rank              int    `json:"rank"`
	Description       string `json:"description"`
	PromptDescription string `json:"prompt_description"`
	Builtin           bool   `json:"builtin,omitempty"`
	Default           bool   `json:"default,omitempty"` // exactly one intent should be marked default
}

/*
 * EmbedConfig configures the embedding endpoint used to rank tools.
 * desc: Whether tool search embeds at all, and the endpoint, key and model it
 *       embeds with. Empty endpoint or key falls back to the LLM's own.
 *
 *       top_k and threshold used to be here. They sized a ranker that returned
 *       a fixed number of tools above a fixed score; how many the planner can
 *       be shown is decided by how much of its prompt the tool index fills, not
 *       by a count. Both were read into config and neither reached the agent.
 */
type EmbedConfig struct {
	Enabled  bool   `json:"enabled"`
	Endpoint string `json:"endpoint"`
	APIKey   string `json:"api_key"`
	Model    string `json:"model"`
}

/*
 * ChannelsConfig groups configuration for all communication channels.
 * desc: Contains sub-configs for CLI, web, Telegram, and Discord channels.
 */
type ChannelsConfig struct {
	CLI      CLIChannelConfig      `json:"cli"`
	Web      WebChannelConfig      `json:"web"`
	Telegram TelegramChannelConfig `json:"telegram"`
	Discord  DiscordChannelConfig  `json:"discord"`
}

/*
 * CLIChannelConfig configures the CLI channel.
 * desc: Controls whether the interactive CLI channel is enabled.
 */
type CLIChannelConfig struct {
	Enabled bool `json:"enabled"`
}

/*
 * WebChannelConfig configures the web UI channel.
 * desc: Controls whether the web channel is enabled and which port it listens on.
 */
type WebChannelConfig struct {
	Enabled bool `json:"enabled"`
	Port    int  `json:"port"`
	// Host is the interface to listen on. Empty means 127.0.0.1, which is where
	// this server belongs unless somebody decides otherwise: it carries no TLS,
	// so a wider address sends the password and the session token in clear, and
	// its first visitor claims the node.
	//
	// Set it to 0.0.0.0 to reach the interface from another machine without a
	// tunnel. Two things then apply, and neither is a formality. The node must
	// already be claimed — an unclaimed node is forced back to loopback whatever
	// this says, because a setup page on a network is a giveaway. And the
	// credentials still travel unencrypted, which is worth a firewall rule
	// restricting who can reach the port.
	Host string `json:"host,omitempty"`
}

/*
 * TelegramChannelConfig configures the Telegram bot channel.
 * desc: Controls whether the Telegram channel is enabled and holds the bot token.
 */
type TelegramChannelConfig struct {
	Enabled bool   `json:"enabled"`
	Token   string `json:"token"`
}

/*
 * DiscordChannelConfig configures the Discord bot channel.
 * desc: Controls whether the Discord channel is enabled and holds the bot token.
 */
type DiscordChannelConfig struct {
	Enabled bool   `json:"enabled"`
	Token   string `json:"token"`
}

/*
 * APIConfig configures the REST API server.
 * desc: Controls whether the API is enabled, its port, and authentication credentials.
 */
type APIConfig struct {
	Enabled   bool   `json:"enabled"`
	Port      int    `json:"port"`
	AuthToken string `json:"auth_token"` // legacy bearer token (backward compat)
	JWTSecret string `json:"jwt_secret"` // auto-generated if empty
}

/*
 * ToolsConfig groups configuration for built-in tool categories.
 * desc: Contains sub-configs for bash, file, web, and sysinfo tools.
 */
type ToolsConfig struct {
	Bash    BashToolConfig    `json:"bash"`
	File    FileToolConfig    `json:"file"`
	Web     WebToolConfig     `json:"web"`
	Sysinfo SysinfoConfig     `json:"sysinfo"`
	Compute ComputeToolConfig `json:"compute"`
}

/*
 * ComputeToolConfig configures the LLM-powered compute tool.
 * desc: Controls whether compute nodes are enabled and the max code execution timeout.
 */
type ComputeToolConfig struct {
	Enabled    bool `json:"enabled"`
	TimeoutSec int  `json:"timeout_sec"` // max code execution time (default 120)
}

/*
 * BashToolConfig configures the bash/shell execution tool.
 * desc: Controls whether bash is enabled and which shell binary to use.
 */
type BashToolConfig struct {
	Enabled bool   `json:"enabled"`
	Shell   string `json:"shell"`
}

/*
 * FileToolConfig configures the file read/write tool.
 * desc: Controls whether file operations are enabled and restricts access to allowed paths.
 */
type FileToolConfig struct {
	Enabled      bool     `json:"enabled"`
	AllowedPaths []string `json:"allowed_paths"`
}

/*
 * WebToolConfig configures the web search/fetch tool.
 * desc: Controls whether web tools are enabled.
 */
type WebToolConfig struct {
	Enabled bool `json:"enabled"`
	// SearchProvider is "brave" (the Brave Search API), "firecrawl"
	// (Firecrawl's keyless search) or "ddg" (DuckDuckGo, scraped). Empty or a
	// retired value ("sonar", "startpage") means brave when there is a Brave
	// key and firecrawl when there is not.
	SearchProvider string `json:"search_provider"`
	// SearchAPIKey is the Brave Search API key. Empty reads BRAVE_API_KEY.
	SearchAPIKey   string  `json:"search_api_key"`
	SearchDelaySec float64 `json:"search_delay_sec"` // min seconds between search requests (default 1.5)
}

/*
 * SysinfoConfig configures the system information tool.
 * desc: Controls whether the sysinfo tool is enabled.
 */
type SysinfoConfig struct {
	Enabled bool `json:"enabled"`
}

/*
 * Load reads a JSON config file from disk.
 * desc: Parses the JSON file at the given path, applies defaults for missing fields, and resolves environment variables and paths.
 * param: path - filesystem path to the JSON config file (supports ~ expansion)
 * return: the parsed and resolved Config, or an error if reading or parsing fails
 */
func Load(path string) (*Config, error) {
	path = expandPath(path)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: read %s: %w", path, err)
	}
	cfg := Default()
	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("config: parse %s: %w", path, err)
	}
	cfg.resolve()
	cfg.path = path
	if _, ok := agent.ParseDAGMode(cfg.Agent.DAGMode); !ok {
		return nil, fmt.Errorf("config: %s: agent.dag_mode is %q, not one of %v",
			path, cfg.Agent.DAGMode, agent.DAGModes())
	}
	if _, ok := agent.ParseExecutionMode(cfg.Agent.ExecutionMode); !ok {
		// Refused at load rather than corrected at use. Read at use, an unknown
		// value compares unequal to "autonomous" and the node runs interactive
		// forever — which is a working daemon doing the opposite of what the
		// file asks, and nothing anywhere says so.
		return nil, fmt.Errorf("config: %s: agent.execution_mode is %q, not one of %v",
			path, cfg.Agent.ExecutionMode, agent.ExecutionModes())
	}
	return cfg, nil
}

// Path returns the file this config was loaded from ("" if built in-memory).
func (c *Config) Path() string { return c.path }

// SetPluginsPersisted updates the active plugin list in memory and writes it back
// to the source config file, touching ONLY the `plugins` key so every other
// setting is preserved verbatim. Errors if there is no source path or the write
// fails; the caller can still treat the in-memory activation as done.
func (c *Config) SetPluginsPersisted(names []string) error {
	c.Plugins = names
	if c.path == "" {
		return fmt.Errorf("config: no source file to persist to")
	}
	raw, err := os.ReadFile(c.path)
	if err != nil {
		return fmt.Errorf("config: read %s: %w", c.path, err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return fmt.Errorf("config: parse %s: %w", c.path, err)
	}
	nb, _ := json.Marshal(names)
	m["plugins"] = nb
	out, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(c.path, out, 0o644)
}

// SetRemotePluginHostPersisted updates the remote plugin host URL in memory and
// writes it back to the source config, touching ONLY `remote_plugin_host`. Mirrors
// SetPluginsPersisted so plugin_option can persist the host from chat.
func (c *Config) SetRemotePluginHostPersisted(url string) error {
	c.RemotePluginHost = url
	if c.path == "" {
		return fmt.Errorf("config: no source file to persist to")
	}
	raw, err := os.ReadFile(c.path)
	if err != nil {
		return fmt.Errorf("config: read %s: %w", c.path, err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return fmt.Errorf("config: parse %s: %w", c.path, err)
	}
	vb, _ := json.Marshal(url)
	m["remote_plugin_host"] = vb
	out, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(c.path, out, 0o644)
}

/*
 * resolve expands paths and env vars after loading.
 * desc: Processes environment variable substitution and tilde expansion on all relevant config fields.
 */
func (c *Config) resolve() {
	c.Agent.DataDir = expandPath(resolveEnv(c.Agent.DataDir))
	// Workspace defaults to <DataDir>/workspace if not set
	if c.Agent.Workspace == "" {
		c.Agent.Workspace = c.Agent.DataDir + "/workspace"
	} else {
		c.Agent.Workspace = expandPath(resolveEnv(c.Agent.Workspace))
	}
	c.LLM.APIKey = resolveEnv(c.LLM.APIKey)
	c.LLM.Endpoint = resolveEnv(c.LLM.Endpoint)
	c.Executor.APIKey = resolveEnv(c.Executor.APIKey)
	c.Executor.Endpoint = resolveEnv(c.Executor.Endpoint)
	for name, p := range c.Providers {
		p.APIKey = resolveEnv(p.APIKey)
		p.Endpoint = resolveEnv(p.Endpoint)
		c.Providers[name] = p
	}
	c.keysByProvider()
	c.Channels.Telegram.Token = resolveEnv(c.Channels.Telegram.Token)
	c.Channels.Discord.Token = resolveEnv(c.Channels.Discord.Token)
	c.API.AuthToken = resolveEnv(c.API.AuthToken)
	for i, d := range c.SkillsDirs {
		c.SkillsDirs[i] = expandPath(resolveEnv(d))
	}

	// Auto-detect shell if set to "auto"
	if c.Tools.Bash.Shell == "auto" || c.Tools.Bash.Shell == "" {
		if runtime.GOOS == "windows" {
			c.Tools.Bash.Shell = "powershell"
		} else {
			c.Tools.Bash.Shell = "sh"
		}
	}
}

/*
 * resolveEnv replaces ${VAR} patterns with environment variable values.
 * desc: Uses os.Expand to substitute environment variable references in the string.
 * param: s - input string potentially containing ${VAR} patterns
 * return: the string with all environment variables expanded
 */
func resolveEnv(s string) string {
	if !strings.Contains(s, "${") {
		return s
	}
	return os.Expand(s, os.Getenv)
}

/*
 * expandPath expands ~ to the user's home directory.
 * desc: Replaces a leading tilde with the current user's home directory path.
 * param: p - filesystem path potentially starting with ~
 * return: the expanded path
 */
func expandPath(p string) string {
	if !strings.HasPrefix(p, "~") {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	return filepath.Join(home, p[1:])
}

// The plugin tools take a narrow interface rather than this whole type, so an
// application embedding the engine can supply its own configuration. These six
// methods are kaiju's implementation of it — see tools.PluginConfig.

// PluginNames are the plugins currently marked active.
func (c *Config) PluginNames() []string { return c.Plugins }

// SetPluginNames records a change and persists it to the config file.
func (c *Config) SetPluginNames(names []string) error { return c.SetPluginsPersisted(names) }

// PluginHost is the base URL of the out-of-process plugin host, empty when
// there is none.
func (c *Config) PluginHost() string { return c.RemotePluginHost }

// SetPluginHost records the host a plugin was found at and persists it.
func (c *Config) SetPluginHost(url string) error { return c.SetRemotePluginHostPersisted(url) }

// PluginHostStart is the command that launches the plugin host, empty for the
// default.
func (c *Config) PluginHostStart() string { return c.RemotePluginStart }

// PluginWorkspace is where a plugin host runs and writes.
func (c *Config) PluginWorkspace() string { return c.Agent.Workspace }

// Keys are kept per provider, in Providers, and every lane takes the key of the
// provider it names. A lane holds a provider and a model, never a key, so two
// lanes on two providers each have the right one.

/*
 * keysByProvider moves the reasoning lane's key into Providers under the
 * reasoning provider, where every lane looks.
 * desc: For files written before keys were kept per provider. A provider that
 *       already has a key keeps it. The lane's copy is cleared either way, so a
 *       later change of provider cannot carry one provider's key to another.
 */
func (c *Config) keysByProvider() {
	if c.LLM.APIKey == "" || c.LLM.Provider == "" {
		return
	}
	if c.Providers == nil {
		c.Providers = map[string]ProviderConfig{}
	}
	p := c.Providers[c.LLM.Provider]
	if p.APIKey == "" {
		p.APIKey = c.LLM.APIKey
		if p.Endpoint == "" {
			p.Endpoint = c.LLM.Endpoint
		}
		c.Providers[c.LLM.Provider] = p
	}
	c.LLM.APIKey = ""
}

// Lane is what a lane's client is built with.
type Lane struct {
	Provider, Endpoint, APIKey string
}

/*
 * lane resolves a lane's provider, endpoint and key: the lane's own endpoint
 * and key where it sets them, else its provider's. A key still held on the
 * reasoning lane (a config built in code, not loaded) counts as its provider's.
 */
func (c *Config) lane(provider, endpoint, key string) Lane {
	p := c.Providers[provider]
	if endpoint == "" {
		endpoint = p.Endpoint
	}
	if key == "" {
		key = p.APIKey
	}
	if key == "" && provider == c.LLM.Provider {
		key = c.LLM.APIKey
	}
	return Lane{Provider: provider, Endpoint: endpoint, APIKey: key}
}

// ReasoningLane is what the reasoning lane's client is built with.
func (c *Config) ReasoningLane() Lane {
	return c.lane(c.LLM.Provider, c.LLM.Endpoint, "")
}

// ExecutorLane is what the executor lane's client is built with: its own
// provider, or the reasoning lane's.
func (c *Config) ExecutorLane() Lane {
	if c.Executor.Provider == "" || c.Executor.Provider == c.LLM.Provider {
		l := c.ReasoningLane()
		if c.Executor.Endpoint != "" {
			l.Endpoint = c.Executor.Endpoint
		}
		if c.Executor.APIKey != "" {
			l.APIKey = c.Executor.APIKey
		}
		return l
	}
	return c.lane(c.Executor.Provider, c.Executor.Endpoint, c.Executor.APIKey)
}
