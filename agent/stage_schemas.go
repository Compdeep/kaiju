package agent

import (
	"encoding/json"
	"fmt"

	"github.com/Compdeep/kaiju/agent/llm"
)

// ── Stage schemas ───────────────────────────────────────────────────────────
//
// The shape each reasoning stage asks the model for. Not tools: nothing here is
// registered, nothing here is executed, and the registry has never heard of any
// of them. A tool is bash, web_search, file_read — a capability the agent can
// call. These are declared in a tool's clothing because that is the shape the
// provider takes a schema in.
//
// Declaring one is what asks for the shape; it is not what enforces it. A
// request carrying a single one of these, with the model pinned to it, is
// rewritten at Client.Complete into a schema request the provider constrains as
// the model writes — see llm/structured.go, which measured what the tool-calling
// wire actually guarantees (0 of 3 replies valid) against what this buys
// (3 of 3).
//
// A stage whose schema cannot be constrained is named at startup rather than
// left to look like the ones that can — see schema_check.go.

// extractToolArgs returns the arguments string from the first tool call in
// the response, or falls back to the message content if the model didn't
// call the tool. Errors only when the response is structurally empty.
func extractToolArgs(resp *llm.ChatResponse) (string, error) {
	if resp == nil || len(resp.Choices) == 0 {
		return "", fmt.Errorf("llm response: no choices")
	}
	choice := resp.Choices[0]
	if len(choice.Message.ToolCalls) > 0 {
		return choice.Message.ToolCalls[0].Function.Arguments, nil
	}
	// Fallback: model didn't call the tool, returned plain content.
	// Some providers/models occasionally do this; let the caller's
	// existing JSON parser try to handle it.
	if choice.Message.Content != "" {
		return choice.Message.Content, nil
	}
	return "", fmt.Errorf("llm response: empty content and no tool calls")
}

// ── The schemas ─────────────────────────────────────────────────────────────
//
// One per stage that parses what comes back. Each mirrors the Go struct that
// reads it — in compute.go, reflection.go and the rest — written as JSON Schema
// so the provider can constrain what the model writes.

func curatorSchema() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name:        "submit_summary",
			Description: "Submit the curated summary of relevant context.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"summary": {
						"type": "string",
						"description": "Verbatim relevant content extracted from the sources, ordered by relevance to the query. Empty if nothing relevant."
					}
				},
				"required": ["summary"]
			}`),
		},
	}
}

// reflectorSchema is the reflection decision.
//
// progress carries "" as an enum member on purpose. The struct reads an absent
// progress as "productive" (see ReflectionOutput) and the scheduler's streak
// counter resets on anything that is not "diminishing" — both were written when
// a field could simply be left out. Strict decoding closes the schema and marks
// every property required, so nothing can be left out any more: without ""
// present, a reflector with no view on the trend has to claim one, and the only
// other thing it can claim is the value that ends a run after two of them.
//
// It is not offered in the prompt, which still asks for "productive" when
// unsure. It is here so the schema permits what the Go on both sides already
// handles.
func reflectorSchema() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name:        "reflector_decision",
			Description: "Submit the reflection decision.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"decision": {
						"type": "string",
						"enum": ["continue", "replan", "conclude"],
						"description": "What to do next."
					},
					"progress": {
						"type": "string",
						"enum": ["", "productive", "diminishing"],
						"description": "How the recent cycles are trending. Use 'productive' when unsure; '' is accepted and read the same way. Two consecutive 'diminishing' batches downgrade replan→conclude; see prompt for rules."
					},
					"summary": {
						"type": "string",
						"description": "What happened, current state, and SPECIFIC error messages from failures (exact module names, paths, error text)."
					},
					"next": {
						"type": "string",
						"description": "Only if replan: what needs to happen next, in one or two sentences. Name the move, not the call that performs it, and write NO parameter values — no formats, identifiers, addresses or settings to use instead. The stage that plans owns those. What failed goes in 'failure', not here."
					},
					"failure": {
						"type": "string",
						"description": "Only if replan after a failure: what was tried and what came back, quoted exactly from the timeline — the inputs the step used and the error text it returned. Copy; do not paraphrase, correct, or add a value that is not there."
					},
					"outcome": {
						"type": "string",
						"description": "Only if conclude: final answer for the user."
					},
					"aggregate": {
						"type": "boolean",
						"description": "Only if conclude: whether the aggregator should run on the outcome."
					}
				},
				"required": ["decision", "summary"]
			}`),
		},
	}
}

// groupReviewSchema is the verdict on a set of sibling calls.
//
// One entry per step the reviewer judges unusable. A step it does not name is
// usable and untouched, so the ordinary reply — everything worked — is an empty
// list rather than a roll call.
//
// params carries the whole parameter object, not the changed keys. A patch
// would have to say how it merges, and the two sides would eventually disagree
// about a key that was dropped rather than left alone. It is required, with {}
// as the value for retry and give_up: strict cannot reach this stage, so an
// entry saying correct with no params would otherwise re-run the call unchanged
// and the reviewer's correction would be lost.
func groupReviewSchema() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name:        "submit_group_review",
			Description: "Say which of these sibling calls are unusable, and what to do about each.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"reason": {
						"type": "string",
						"description": "One sentence on what separates the usable replies from the rest. Write \"\" when every reply is usable."
					},
					"unusable": {
						"type": "array",
						"description": "One entry per step whose reply cannot be used. Empty when they are all fine. A step not named here is left alone.",
						"items": {
							"type": "object",
							"properties": {
								"tag": {"type": "string", "description": "The tag of the step, exactly as given."},
								"action": {
									"type": "string",
									"enum": ["retry", "correct", "give_up"],
									"description": "retry: run it again unchanged. correct: run it again with the params below. give_up: no parameters will fix it."
								},
								"params": {"type": "object", "additionalProperties": true, "description": "Only when action is correct: the COMPLETE parameter object for the new call, e.g. {\"first\": \"a\", \"second\": 2}. Carry every parameter through, changing only what was wrong. Write {} for retry and give_up."},
								"why": {"type": "string", "description": "What is wrong with this reply, in a few words."}
							},
							"required": ["tag", "action", "params"]
						}
					}
				},
				"required": ["reason", "unusable"]
			}`),
		},
	}
}

// A step's required list is written out here. These five stages cannot be
// carried by strict — params is a map whose keys are whatever the named tool
// takes — so nothing outside this file makes a property mandatory, and a step
// arriving without params is dispatched with none and rejected by the tool.
func observerSchema() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name:        "submit_observation",
			Description: "Submit the observer's decision about the completed node.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"action": {
						"type": "string",
						"enum": ["continue", "inject", "cancel", "reflect"]
					},
					"reason": {"type": "string"},
					"steps": {
						"type": "array",
						"description": "When action=inject: new steps to add. Each is {tool, params, depends_on, tag}.",
						"items": {
							"type": "object",
							"properties": {
								"tool": {"type": "string"},
								"params": {"type": "object", "additionalProperties": true, "description": "The tool's parameters, as an object whose keys are the parameter names in that tool's signature, e.g. {\"path\": \"project/app/server.js\"}. Write {} for a tool that takes none. A value may be a reference to an earlier step, written ${step.<that step's tag>.<dot-path into its output>}: {\"url\": \"${step.find_docs.results.0.url}\"}."},
								"depends_on": {"type": "array", "items": {"type": "integer"}},
								"tag": {"type": "string"}
							},
							"required": ["tool", "params"]
						}
					},
					"cancel": {
						"type": "array",
						"description": "When action=cancel: tags or IDs to cancel.",
						"items": {"type": "string"}
					}
				},
				"required": ["action", "reason"]
			}`),
		},
	}
}

// holmesSchema defines the function-calling schema for one iteration of the
// Holmes investigator. The model emits ONE thought + one or more actions OR a
// final conclusion. Actions run in parallel; Holmes sees all results on the
// next iteration.
func holmesSchema() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name:        "submit_investigation",
			Description: "Submit one Holmes investigation iteration: a thought + one or more actions, or a final RCA conclusion.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"reasoning": {
						"type": "string",
						"description": "Holmes-style first-person prose explaining the current state of the investigation. One paragraph, max ~200 words. This is what Watson reads and what is fed back to you on the next iteration."
					},
					"hypothesis": {
						"type": "string",
						"description": "Your current working theory in one line, plain English. When concluding, this is the proven root cause."
					},
					"actions": {
						"type": "array",
						"description": "Read-only diagnostic actions to perform in parallel. Each action runs as its own tool call; you see all results on the next iteration. Set to empty array or omit when concluding.",
						"items": {
							"type": "object",
							"properties": {
								"tool": {"type": "string", "description": "Tool name from the available tools list"},
								"params": {"type": "object", "additionalProperties": true, "description": "The tool's parameters, as an object whose keys are the parameter names in that tool's signature. ALWAYS wrap them in params, never put fields at the action top level. Example for bash: {\"command\": \"cat .services/backend.err.log\"}. Example for service: {\"action\": \"logs\", \"name\": \"backend\", \"stream\": \"err\"}. Example for file_read: {\"path\": \"/path/to/file\"}. Required params for the chosen tool MUST be present; write {} only for a tool that takes none."}
							},
							"required": ["tool", "params"]
						}
					},
					"conclude": {
						"type": "boolean",
						"description": "True when you have enough evidence to name the root cause, OR when you've exhausted reasonable hypotheses. False to continue investigating."
					},
					"rca": {
						"type": ["object", "null"],
						"description": "The final root-cause analysis. Set ONLY when conclude is true; null otherwise.",
						"properties": {
							"root_cause": {
								"type": "string",
								"description": "One-sentence statement of the underlying defect. Not a symptom."
							},
							"evidence": {
								"type": "array",
								"items": {"type": "string"},
								"description": "List of observed facts that support the root cause. Each entry is a concrete observation, not a guess."
							},
							"confidence": {
								"type": "string",
								"enum": ["high", "medium", "low"],
								"description": "How certain you are. Use low when you ran out of iterations or cannot prove the theory."
							},
							"suggested_strategy": {
								"type": "string",
								"description": "One paragraph for the fix planner: what kind of change is needed (architectural direction), not the exact code."
							},
							"affected_files": {
								"type": "array",
								"items": {"type": "string"},
								"description": "Every file you believe carries the same pattern as the root cause, so the fix planner can fan one plan across all of them. Empty when the fault is in one file."
							}
						}
					}
				},
				"required": ["reasoning", "hypothesis", "conclude"]
			}`),
		},
	}
}

// A step's required list is written out here. These five stages cannot be
// carried by strict — params is a map whose keys are whatever the named tool
// takes — so nothing outside this file makes a property mandatory, and a step
// arriving without params is dispatched with none and rejected by the tool.
func debuggerSchema() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name:        "submit_fix_plan",
			Description: "Submit the debugger's diagnosis and fix plan.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"summary": {
						"type": "string",
						"description": "Diagnosis of the root cause."
					},
					"steps": {
						"type": "array",
						"description": "Fix plan steps. Each is {tool, params, depends_on, tag}.",
						"items": {
							"type": "object",
							"properties": {
								"tool": {"type": "string"},
								"params": {"type": "object", "additionalProperties": true, "description": "The tool's parameters, as an object whose keys are the parameter names in that tool's signature, e.g. {\"path\": \"project/app/server.js\"}. Write {} for a tool that takes none. A value may be a reference to an earlier step, written ${step.<that step's tag>.<dot-path into its output>}: {\"url\": \"${step.find_docs.results.0.url}\"}."},
								"depends_on": {"type": "array", "items": {"type": "integer"}},
								"tag": {"type": "string"}
							},
							"required": ["tool", "params"]
						}
					}
				},
				"required": ["summary", "steps"]
			}`),
		},
	}
}

// withRecord adds task_record, for a run whose conversation keeps one: a closed
// schema makes every property required, so a run with no record is not made
// to write one.
func preflightSchema(withRecord bool) llm.ToolDef {
	record := ""
	if withRecord {
		record = `,
					"task_record": ` + taskRecordSchema
	}
	// The context shape comes from PreflightContext, not from a copy written
	// here — see PreflightContextSchema. It is the field that carries every URL,
	// path and selector to a planner that cannot see the conversation, so a
	// description of it that has drifted from what Go reads loses exactly what
	// it exists to carry.
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name:        "submit_preflight",
			Description: "Submit the preflight classification.",
			Parameters: json.RawMessage(fmt.Sprintf(`{
				"type": "object",
				"properties": {
					"intent": {
						"type": "string",
						"description": "Intent rank name from the registry, e.g. rank(0), rank(100), etc."
					},
					"skills": {
						"type": "array",
						"items": {"type": "string"},
						"description": "Skill keys relevant to this query."
					},
					"groups": {
						"type": "array",
						"items": {"type": "string", "enum": %s},
						"description": "The groups of work this request needs. The planner is shown only their tools."
					},
					"context": %s,
					"compute_mode": {
						"type": "string",
						"enum": ["", "shallow", "deep"],
						"description": "Authoritative compute-node depth. 'deep' = build a new codebase. 'shallow' = one-off script / calculation / ranking (even over many inputs). '' = no compute needed. Presence of existing workspace files is NOT a signal."
					},
					"needs_synthesis": {
						"type": "boolean",
						"description": "True when the answer needs a written-up synthesis over gathered evidence: deep/multi-source research, a report or analysis, or 'build/flesh out/draft a section/document'. False for a single fact lookup, a yes/no, or a quick status check. When true, the run always ends with the aggregator (full synthesis) rather than a short reflector summary."
					}%s
				},
				"required": ["intent", "context", "compute_mode"]
			}`, groupEnum(), PreflightContextSchema(), record)),
		},
	}
}

// routeSchema is the auto lane's tool: the decision, and the words to look up.
// No skills, intent or categories — those are decided only on the agentic path.
//
// lacking_context is bounded, and that is not tidiness. The request is rewritten
// into a closed schema before it is sent (llm.closedSchema), which requires
// every property and orders them as Go sorts map keys — so on most providers
// this array is both compelled and generated BEFORE mode, the field the call
// exists to produce. Unbounded, it can spend the whole reply budget: measured
// against the prompt that failed, three replies of five were cut mid-array with
// the mode never written, and an unparseable reply is answered by routing to
// chat. Bounded, five of five answered.
//
// Four short items is more than this has ever needed — it names a word to look
// up, not a summary of the conversation — and leaves the budget for the
// decision.
func routeSchema() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name:        "route",
			Description: "Route the user's latest message to a handling mode.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"mode": { "type": "string", "enum": ["chat", "agent"] },
					"lacking_context": {
						"type": "array",
						"items": { "type": "string", "maxLength": 40 },
						"maxItems": 4,
						"description": "Up to four short words or phrases to look up in earlier messages, when answering needs something said earlier that is not in the summary or the messages shown. Use the words the conversation itself would have used — they are matched against the earlier text as written. Leave empty when what is shown is enough."
					},
					"think": {
						"type": "boolean",
						"description": "Whether answering this message is worth reasoning about before replying. False for a greeting, a thank-you, a restatement, or anything answerable in a sentence or two from what is already in front of you. True when it needs comparing, weighing, working through or drafting at length. Most conversation is false."
					}
				},
				"required": ["mode"]
			}`),
		},
	}
}

// recallSchema is the chat lane's tool: the words to look up, and nothing else.
//
// Separate from routeSchema rather than shared with it, because the two lanes
// ask different questions. The chat lane's mode is already decided, and asking
// for it again is not merely wasteful — the request is rewritten into a closed
// schema before it is sent (llm.closedSchema), which makes every property
// required and orders them as Go sorts map keys. So a mode nobody wanted was
// compelled, and the words were generated before it, inside one small budget.
// One turn spent that whole budget listing words, was cut off mid-value, and
// the reply would not parse — which is answered by routing to chat, a decision
// this lane had already made.
//
// With no mode in the reply there is nothing for the words to starve.
func recallSchema() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name:        "recall",
			Description: "Name what this turn needs from earlier in the conversation.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"lacking_context": {
						"type": "array",
						"items": { "type": "string", "maxLength": 40 },
						"maxItems": 4,
						"description": "Up to four short words or phrases to look up in the earlier messages of this conversation. They are matched against the earlier text as written, one at a time. Empty when what is shown is enough, which is most of the time."
					},
					"think": {
						"type": "boolean",
						"description": "Whether answering this message is worth reasoning about before replying. False for a greeting, a thank-you, a restatement, or anything answerable in a sentence or two from what is already in front of you. True when it needs comparing, weighing, working through or drafting at length. Most conversation is false."
					}
				},
				"required": ["lacking_context"]
			}`),
		},
	}
}

func architectSchema() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name:        "submit_blueprint",
			Description: "Submit the architect's blueprint and task plan.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"blueprint": {
						"type": "string",
						"description": "Full markdown blueprint document."
					},
					"project_root": {
						"type": "string",
						"description": "Project root directory path, e.g. project/kaiju_webapp. All file paths, setup commands, service workdirs, and validators use this as their base."
					},
					"interfaces": {
						"type": "string",
						"description": "API contracts and types, as a JSON object written INSIDE A STRING: \"{\\\"POST /api/todos\\\": {\\\"body\\\": {\\\"title\\\": \\\"string\\\"}}}\". Its keys are the endpoint and type names you are choosing, which is why it travels as a string. Write \"\" when the project defines none."
					},
					"schema": {
						"type": "string",
						"description": "Database schema as {type, tables}, as a JSON object written INSIDE A STRING: \"{\\\"type\\\": \\\"postgres\\\", \\\"tables\\\": {\\\"todos\\\": {\\\"id\\\": \\\"serial primary key\\\"}}}\". Write \"\" when the project has no database."
					},
					"setup": {
						"type": "array",
						"items": {"type": "string"},
						"description": "Sequential shell commands run before coders."
					},
					"tasks": {
						"type": "array",
						"description": "Work items, one per file or coherent unit.",
						"items": {
							"type": "object",
							"properties": {
								"goal": {"type": "string"},
								"task_files": {
									"type": "array",
									"items": {"type": "string"},
									"description": "Exactly ONE file path. A second path is not edited."
								},
								"brief": {"type": "string"},
								"execute": {"type": "string", "description": "Shell command run AFTER this coder finishes."},
								"service": {
									"type": "object",
									"properties": {
										"command": {"type": "string"},
										"name": {"type": "string"},
										"workdir": {"type": "string"},
										"port": {"type": "integer"}
									}
								},
								"depends_on_tasks": {
									"type": "array",
									"items": {"type": "integer"}
								}
							},
							"required": ["goal", "task_files"]
						}
					},
					"services": {
						"type": "array",
						"description": "Top-level long-running processes.",
						"items": {
							"type": "object",
							"properties": {
								"name": {"type": "string"},
								"command": {"type": "string"},
								"workdir": {"type": "string"},
								"port": {"type": "integer"}
							},
							"required": ["name", "command"]
						}
					},
					"validation": {
						"type": "array",
						"description": "Structural health checks.",
						"items": {
							"type": "object",
							"properties": {
								"name": {"type": "string"},
								"check": {"type": "string"},
								"expect": {"type": "string"}
							},
							"required": ["name", "check"]
						}
					}
				},
				"required": ["blueprint", "tasks"]
			}`),
		},
	}
}

// coderSchema builds the Coder's reply shape. editable says whether a file
// this call may edit already exists.
//
// When it does not, "edits" is left out. Both fields used to be offered on
// every call, with which one applies said only in their descriptions — so a
// Coder naming a brand new file could reply with text replacements for content
// that was never written, and the run failed on "no such file or directory".
// It came down to which of two allowed answers the model happened to give:
// two runs with identical inputs went opposite ways, one writing its file and
// one failing on it. An answer that cannot be carried out should not be on
// offer, which settles it before the model is asked rather than after it
// replies.
func coderSchema(editable bool) llm.ToolDef {
	// Edits are offered only for a file that exists, because there is nothing to
	// replace in a file that does not. Everything else is offered unconditionally:
	// status, summary and blocked are how the coder reports, and a coder that cannot
	// report is a coder that must invent.
	editsField := ""
	statuses := `"created", "no_change", "blocked"`
	whichStatus := "Use created for the file's content. Use no_change if it already satisfies the goal. Use blocked if you cannot meet the goal with what you were given."
	if editable {
		statuses = `"edited", "created", "no_change", "blocked"`
		whichStatus = "Use edited with replacements — prefer this, since an edit needs only the part you are changing. Use created only to replace the whole file, which loses anything you did not reproduce. Use no_change if it already satisfies the goal. Use blocked if you cannot meet the goal with what you were given."
		editsField = `,
					"edits": {
						"type": "array",
						"description": "Replacements within an EXISTING file. Each is applied in order to the result of the one before it.",
						"items": {
							"type": "object",
							"properties": {
								"lines": {
									"type": "array",
									"items": {"type": "integer"},
									"description": "[first, last] — the lines where old_content is, counting from 1 and including both ends. Give these whenever you know them: without them, text that appears more than once is refused because which occurrence you meant is unknown. Read the file with numbered:true to get them."
								},
								"old_content": {"type": "string", "description": "The exact text to replace, verbatim including whitespace. It is checked against the lines you named — if it is not there, the edit is refused and you are told what is."},
								"new_content": {"type": "string", "description": "What replaces it."},
								"why": {"type": "string", "description": "Why this edit, in a few words. Recorded, never matched."}
							},
							"required": ["old_content", "new_content"]
						}
					}`
	}
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name:        "submit_code",
			Description: "Report what you did to the file. Say which of the four outcomes happened, then describe it.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"status": {
						"type": "string",
						"enum": [` + statuses + `],
						"description": "What happened. ` + whichStatus + `"
					},
					"summary": {
						"type": "string",
						"description": "What you did and why, in one or two lines. Your own words — the engine measures how much changed, so do not state line or byte counts."
					},
					"blocked": {
						"type": "object",
						"description": "Required when status is blocked. Saying you cannot do something is a complete answer and the run recovers from it; writing a file you could not see is not.",
						"properties": {
							"needs": {"type": "string", "description": "What would unblock you, concretely — a file's contents, a path that exists, a decision only the asker can make."},
							"from": {"type": "string", "enum": ["planner", "environment"], "description": "planner when the step needs different or more input. environment when the machine or the file is not as the goal assumes."}
						},
						"required": ["needs", "from"]
					},
					"language": {
						"type": "string",
						"description": "Language identifier (javascript, python, go, html, css, etc.)."
					},
					"filename": {
						"type": "string",
						"description": "Path to write to, relative to the workspace project root."
					},
					"code": {
						"type": "string",
						"description": "Complete file content. Required when status is created."
					},
					"execute": {
						"type": "string",
						"description": "Shell command that runs the file you just wrote, relative to the workspace project root — for example: python3 compute.py. Give it whenever the printed output of the file is the answer; without it the file is written and never runs."
					}` + editsField + `
				},
				"required": ["status", "summary"]
			}`),
		},
	}
}
