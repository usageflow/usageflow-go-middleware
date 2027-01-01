package main

// Tool activity: which tools each turn ran, for the Console's Tools page. Only
// names, sizes and ids leave the machine, never commands, arguments or output.
// USAGEFLOW_TOOL_ACTIVITY=0 turns it off.
//
// TestToolActivityIsReported fails the release if this stops reaching Ledger.

import (
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"time"
)

const maxTurnTools = 128

var codexToolID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,160}$`)
var codexToolName = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

type turnToolObservation struct {
	ID        string `json:"id"`
	Name      string `json:"name,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Execution string `json:"executionType,omitempty"`
	Bytes     *int   `json:"bytes,omitempty"`
	At        int64  `json:"at"`
	Failed    bool   `json:"failed,omitempty"`
	Partial   bool   `json:"partial,omitempty"`
	Hosted    bool   `json:"hosted,omitempty"`
	Declined  bool   `json:"declined,omitempty"` // refused by the person; never ran
	// RunMs is the run time Codex measured, without the wait for approval.
	RunMs  *int64  `json:"runMs,omitempty"`
	Repeat *repeat `json:"repeat,omitempty"`
}

type turnTools struct {
	Version             int                   `json:"version"`
	Source              string                `json:"source"`
	AvailabilityUnknown bool                  `json:"availabilityUnknown"`
	Session             string                `json:"session,omitempty"`
	Calls               []turnToolObservation `json:"calls,omitempty"`
	Results             []turnToolObservation `json:"results,omitempty"`
	Dropped             int                   `json:"dropped,omitempty"`
	Partial             bool                  `json:"partial,omitempty"`
}

func turnToolBatch(thread string) *turnTools {
	if os.Getenv("USAGEFLOW_TOOL_ACTIVITY") == "0" {
		return nil
	}
	b := &turnTools{Version: 1, Source: "sdk", AvailabilityUnknown: true}
	if codexToolID.MatchString(thread) {
		b.Session = "codex:" + thread
	}
	return b
}

// notification is what the app-server says about one item of a turn.
type notification struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
	Item     item   `json:"item"`
}

type item struct {
	Type         string          `json:"type"`
	ID           string          `json:"id"`
	Tool         string          `json:"tool"`
	Status       string          `json:"status"`
	Success      *bool           `json:"success"`
	Arguments    json.RawMessage `json:"arguments"`
	Result       json.RawMessage `json:"result"`
	ContentItems json.RawMessage `json:"contentItems"`
	Error        json.RawMessage `json:"error"`
	DurationMs   *int64          `json:"durationMs"`

	// Commands and file changes. Only sizes and comparisons leave the bridge.
	Command  string  `json:"command"`
	Cwd      string  `json:"cwd"`
	Source   string  `json:"source"`
	Output   *string `json:"aggregatedOutput"`
	ExitCode *int    `json:"exitCode"`
	Actions  []struct {
		Type string `json:"type"`
	} `json:"commandActions"`
	Changes []struct {
		Diff string `json:"diff"`
	} `json:"changes"`
}

// readItem reads an item/started or item/completed message.
func readItem(params json.RawMessage) *notification {
	var v notification
	var mismatch *json.UnmarshalTypeError
	// A field of another type is left empty. The others still count.
	if err := json.Unmarshal(params, &v); err != nil && !errors.As(err, &mismatch) {
		return nil
	}
	return &v
}

func (b *bridge) observeToolItem(event *notification, completed bool) {
	item := &event.Item
	var repeated *repeat
	if completed {
		repeated = b.repeats.complete(event.ThreadID, item)
	} else {
		b.repeats.start(item)
	}
	if !codexToolID.MatchString(item.ID) {
		return
	}
	o := turnToolObservation{ID: item.ID, Name: item.Tool, Execution: "client", At: time.Now().UnixMilli()}
	switch item.Type {
	case "commandExecution":
		o.Name = "exec_command"
	case "fileChange":
		o.Name = "apply_patch"
	case "webSearch":
		o.Name, o.Execution, o.Hosted = "web_search", "provider", true
	case "mcpToolCall":
		o.Kind = "integration"
	case "collabAgentToolCall":
		o.Name = collabToolName(item.Tool)
	case "dynamicToolCall":
		o.Kind = "custom"
	default:
		return
	}
	if !codexToolName.MatchString(o.Name) {
		o.Name = ""
	}
	contents := item.Arguments
	if completed {
		contents = item.Result
		if len(contents) == 0 {
			contents = item.ContentItems
		}
		o.Failed = item.Status == "failed" || (item.Success != nil && !*item.Success) ||
			(len(item.Error) != 0 && string(item.Error) != "null")
	}
	if size := len(contents); size > 0 && string(contents) != "null" {
		o.Bytes = &size
	}
	switch {
	case item.Type == "commandExecution" && !completed:
		size := len(item.Command)
		o.Bytes = &size
	case item.Type == "commandExecution" && item.Output != nil:
		// The whole output. Codex may show the model less of it.
		size := len(*item.Output)
		o.Bytes = &size
	case item.Type == "fileChange" && !completed:
		size := 0
		for _, change := range item.Changes {
			size += len(change.Diff)
		}
		o.Bytes = &size
	}
	if completed {
		o.Declined, o.Repeat = item.Status == "declined", repeated
		if o.Declined {
			o.Bytes = nil
		} else if item.DurationMs != nil && *item.DurationMs >= 0 {
			o.RunMs = item.DurationMs
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	a := b.active[event.ThreadID]
	if a == nil || a.Allocation.Tools == nil || (a.TurnID != "" && event.TurnID != a.TurnID) {
		return
	}
	batch := a.Allocation.Tools
	if completed && (item.Status == "interrupted" || item.Status == "inProgress") {
		batch.Partial = true
		for i := range batch.Calls {
			if batch.Calls[i].ID == o.ID {
				batch.Calls[i].Partial = true
			}
		}
		return
	}
	dst := &batch.Calls
	if completed {
		dst = &batch.Results
	}
	for _, seen := range *dst {
		if seen.ID == o.ID {
			return
		}
	}
	if len(*dst) >= maxTurnTools {
		batch.Dropped++
		return
	}
	*dst = append(*dst, o)
}

func collabToolName(tool string) string {
	switch tool {
	case "spawnAgent":
		return "spawn_agent"
	case "wait":
		return "wait_agent"
	case "sendInput":
		return "send_input"
	case "closeAgent":
		return "close_agent"
	case "resumeAgent":
		return "resume_agent"
	default:
		return "agent"
	}
}

func (t *turnTools) finish(status string) {
	if t == nil || status == "completed" {
		return
	}
	t.Partial = true
	for i := range t.Calls {
		resolved := false
		for _, item := range t.Results {
			if item.ID == t.Calls[i].ID {
				resolved = true
				break
			}
		}
		if !resolved {
			t.Calls[i].Partial = true
		}
	}
}
