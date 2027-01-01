package main

// Tool activity: which tools each request offered, called and got results from,
// for the Console's Tools page. Only names, sizes, ids and labels leave the
// machine, never arguments or results. USAGEFLOW_TOOL_ACTIVITY=0 turns it off.
//
// TestToolActivityIsReported fails the release if this stops reaching Ledger.

import (
	"encoding/json"
	"net/http"
	"os"
	"time"

	"github.com/usageflow/usageflow-go-middleware/v2/internal/toolactivity"
)

type toolCollector struct {
	enabled bool
	repeats *toolactivity.Repeats
	// intent is the developer's own choice about shell command labels: "1" or
	// "0". Anything else leaves it to the workflow's admin, and on by default.
	intent  string
	reading chan struct{} // limits how many requests are read at once
}

func newToolCollector() toolCollector {
	return toolCollector{enabled: os.Getenv("USAGEFLOW_TOOL_ACTIVITY") != "0", intent: os.Getenv("USAGEFLOW_TOOL_INTENT"),
		repeats: toolactivity.NewRepeats(), reading: make(chan struct{}, 2)}
}

// observation is what a request says about tools. It is filled in while the
// request is already on its way, so its size adds nothing to the user's wait.
type observation struct {
	done  chan struct{}
	batch *toolactivity.Batch
	size  toolactivity.Size
}

// watch starts collecting for a request that is going ahead. Nothing may write
// to body afterwards.
func (t toolCollector) watch(a *allocation, body []byte, headers http.Header) {
	if !t.enabled {
		return
	}
	a.Tools = &toolactivity.Batch{Version: 1, Source: "proxy"}
	label := t.intent == "1" || t.intent != "0" && !a.IntentOff
	o, now := &observation{done: make(chan struct{})}, time.Now()
	a.Observed = o
	headers = headers.Clone() // the proxy may still change them
	var turn *toolactivity.Turn
	switch headers.Get("X-Claude-Code-Request-Class") {
	case "", "main", "subagent", "workflow": // the others are not the conversation itself
		turn = t.repeats.Enter(headers.Get("X-Claude-Code-Session-Id"), headers.Get("X-Claude-Code-Agent-Id"), now)
	}
	go func() {
		defer close(o.done)
		defer turn.Leave()
		turn.Wait()
		t.reading <- struct{}{}
		defer func() {
			<-t.reading
			if recover() != nil { // a request that cannot be read must still be metered
				o.size, o.batch = toolactivity.Size{}, &toolactivity.Batch{AvailabilityUnknown: true, Partial: true}
			}
		}()
		o.size = toolactivity.Measure(body)
		o.batch = toolactivity.Observe(body, toolactivity.Anthropic, headers, now, turn)
		if label {
			o.batch.Label(body, toolactivity.Anthropic)
		}
	}()
}

// toolTelemetry joins what the request and the response said about tools, or is
// nil when collection is off.
func (a *allocation) toolTelemetry(u usage) *toolactivity.Batch {
	if a.Tools == nil {
		return nil
	}
	var size toolactivity.Size
	if a.Observed != nil {
		<-a.Observed.done
		a.Tools.Merge(a.Observed.batch)
		size = a.Observed.size
	}
	a.Tools.Estimate(size, u.Input+u.CacheCreate+u.CacheRead, u.Output)
	return a.Tools
}

// intentOff reports a workflow whose admin turned shell command labels off.
func intentOff(reply any) bool {
	var out struct {
		ToolPolicy struct {
			IntentOff bool `json:"intentOff"`
		} `json:"toolPolicy"`
	}
	data, err := json.Marshal(reply)
	return err == nil && json.Unmarshal(data, &out) == nil && out.ToolPolicy.IntentOff
}
