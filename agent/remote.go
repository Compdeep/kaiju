package agent

import (
	"context"
	"fmt"
	"log"
)

// Remote execution.
//
// A plan step may name the target it runs on. This package holds only that
// idea: a node carries an opaque Target string, and if the embedding
// application supplied an executor, tool nodes with a target are handed to it
// instead of running locally.
//
// Everything that gives the idea meaning stays outside:
//
//   - what a target NAME is (a host, a node id, a queue, a device serial)
//   - how to REACH one (ssh, http, a p2p transport, a message bus)
//   - how one is CHOSEN (the planner-side logic that decides which target a
//     step belongs on)
//   - what happens at the far end, including whatever authorisation the
//     receiving side applies to work arriving from elsewhere
//
// So this package gains no transport dependency, and an application's routing
// and trust model remain its own.

// RemoteRequest is one tool call to run somewhere other than here.
//
// A struct rather than positional parameters so an executor can be given more
// context later without breaking every implementation.
type RemoteRequest struct {
	// Target is opaque to this package: it is passed through exactly as the
	// planner set it, and only the executor interprets it.
	Target string
	Tool   string
	Params map[string]any

	// Intent is the IGX intent rank the call was gated at locally. The far end
	// is free to re-derive and re-gate; nothing here assumes it trusts this.
	Intent int

	// CorrelationID ties the call back to whatever caused it. Opaque; this
	// package only passes it along.
	CorrelationID string
}

// RemoteExecutor runs a tool call on another target.
//
// Implementations live in the embedding application, which owns the transport.
//
// A nil executor means remote execution is unavailable, and a tool node naming
// another target is refused rather than run here. It used to run locally, on
// the reasoning that this was the behaviour before targets existed — which
// stopped holding once a planner could name a target, since the step then does
// its work on the wrong one.
type RemoteExecutor interface {
	Execute(ctx context.Context, req RemoteRequest) (string, error)
}

// TargetResolver turns the target a step names into the target it runs on, or
// refuses it.
//
// A step's target is what a model wrote, and a model retyping a long
// identifier gets it wrong now and then; only the application knows its
// targets, so only it can say which one was meant, or that none was. This
// package has no opinion on target syntax. Nil runs every step on the target
// it names. The returned error is shown to the planner, so it should say how
// to obtain a valid one — a model that invented a target needs to be told
// where real ones come from.
type TargetResolver func(target string) (string, error)

/*
 * resolveTarget applies the host-supplied resolver, if any.
 * param: target - the target a step names.
 * return: the target the step runs on, or an error when it is refused.
 */
func (a *Agent) resolveTarget(target string) (resolved string, err error) {
	if a.targetResolve == nil {
		return target, nil
	}
	// A check that crashed has not approved the target. Reject it: the next step
	// is a connection to a target named by a model.
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[agent] the target check panicked, rejecting the target: %v", r)
			resolved, err = "", fmt.Errorf("target %q could not be checked", target)
		}
	}()
	return a.targetResolve(target)
}

/*
 * remoteFor reports whether a node should be dispatched remotely.
 * desc: Only tool nodes are remotable — compute and other LLM-bearing node
 *       types run where the agent runs. A target equal to this node's own id
 *       means "here", so it runs locally.
 * param: n - the node about to fire.
 * return: true when the node should go to the executor.
 */
func (a *Agent) remoteFor(n *Node) bool {
	return n != nil &&
		n.Target != "" &&
		n.Target != a.cfg.NodeID &&
		a.remoteExec != nil &&
		n.Type == NodeTool
}

// TargetLister reports which targets a run concerns.
//
// A run may touch more targets than the one its Target names — the host it
// came from, others the same condition was seen on, one a conversation is
// about. Only the application knows which of those count, so it says.
//
// Used for reporting, not routing: nothing is dispatched from this list. Nil
// falls back to the run's own Target, which is all this package can know.
type TargetLister func(t Trigger) []string

/*
 * runTargets returns the targets a run concerns, for reporting.
 * desc: The application's list when it supplies one, otherwise the trigger's
 *       own target alone. Never nil-panics and never routes.
 * param: t - the trigger.
 * return: the targets, or nil when there are none.
 */
func (a *Agent) runTargets(t Trigger) (out []string) {
	if a != nil && a.targetLister != nil {
		// Reporting only, so a crash costs a display and nothing else. Fall back
		// to the run's own target, as no lister does.
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[agent] the target lister panicked, reporting the run's own target: %v", r)
				if t.Target != "" {
					out = []string{t.Target}
				} else {
					out = nil
				}
			}
		}()
		return a.targetLister(t)
	}
	if t.Target != "" {
		return []string{t.Target}
	}
	return nil
}

/*
 * remoteExecute hands a call to the application's executor.
 * desc: A panic in the executor fails the node. The executor dials another
 *       target, and a crash part-way through says nothing about whether the
 *       call landed — so the honest answer is that this step failed, not that it
 *       succeeded and not that it never ran. Recording it as done would claim a
 *       step ran somewhere nobody can check.
 * param: ctx - cancelled with the run.
 * param: req - the call to run elsewhere.
 * return: what the far end returned, or the failure.
 */
/*
 * privilegedExecute hands a root step for this node to Handlers.Privileged,
 * guarded like remoteExecute: a panic there fails the step, never the process.
 */
func (a *Agent) privilegedExecute(ctx context.Context, tool string, params map[string]any, level int, triggerID string) (result string, err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[agent] the privileged executor panicked, failing the step: %v", r)
			result = ""
			err = fmt.Errorf("the privileged executor failed on %s", tool)
		}
	}()
	return a.privileged.Execute(ctx, RemoteRequest{
		Target: a.cfg.NodeID, Tool: tool, Params: params, Intent: level, CorrelationID: triggerID,
	})
}

func (a *Agent) remoteExecute(ctx context.Context, req RemoteRequest) (result string, err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[agent] the remote executor panicked, failing the step: %v", r)
			result = ""
			err = fmt.Errorf("the remote executor failed on %q", req.Target)
		}
	}()
	return a.remoteExec.Execute(ctx, req)
}

/*
 * targetPlatform returns the platform a run's steps run on, for describing
 * tools to the planner.
 * desc: "" for no target, this node's own target or no TargetPlatform, so the
 *       tools are described as they are here. A panicking lookup also gives "":
 *       it changes only a description.
 * param: target - the run's target.
 * return: "windows", "linux" or "".
 */
func (a *Agent) targetPlatform(target string) (platform string) {
	if a == nil || a.platformOf == nil || target == "" || target == a.cfg.NodeID {
		return ""
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[agent] the target platform lookup panicked, describing tools as on this node: %v", r)
			platform = ""
		}
	}()
	return a.platformOf(target)
}
