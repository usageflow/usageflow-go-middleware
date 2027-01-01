package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"os"
	"strings"
)

// repeat says that a command did what an earlier one in the same thread had
// already done. It names the earlier call and nothing else: no path, command or
// hash.
type repeat struct {
	Of string `json:"of"`
	// Same is nil when the outputs cannot be compared.
	Same *bool `json:"same,omitempty"`
	// Edited says whether a file edit came between the two. It is nil when that
	// cannot be known, for example because another command ran that may have
	// written files.
	Edited *bool `json:"edited,omitempty"`
}

const (
	maxRepeatThreads  = 64
	maxRepeatCommands = 1024 // per thread
	maxRunning        = 512
)

type fingerprint [16]byte

// repeats compares the commands of each thread. Fingerprints stay in memory:
// their key is random, is never written anywhere, and changes with every start.
// Only the goroutine that reads the app-server uses it.
type repeats struct {
	key     [32]byte
	threads map[string]map[fingerprint]*ranCommand
	recent  []string // threads, oldest first
	clock   int
	running map[string]started // by item
	edit    span               // the newest finished file edit, in any thread
	writers [2]writer          // the two newest finished calls that may have written files
}

type span struct{ start, end int }

type started struct {
	at     int
	writes bool
}

type writer struct {
	id string
	span
}

type ranCommand struct {
	id string
	span
	output fingerprint
	known  bool // output holds the whole output
}

func newRepeats() *repeats {
	if os.Getenv("USAGEFLOW_TOOL_ACTIVITY") == "0" {
		return nil
	}
	r := &repeats{threads: map[string]map[fingerprint]*ranCommand{}, running: map[string]started{}}
	if _, err := rand.Read(r.key[:]); err != nil {
		return nil
	}
	return r
}

func (r *repeats) sum(parts ...string) fingerprint {
	h := hmac.New(sha256.New, r.key[:])
	for _, part := range parts {
		inner := sha256.Sum256([]byte(part))
		h.Write(inner[:])
	}
	var full [sha256.Size]byte
	return fingerprint(h.Sum(full[:0])[:16])
}

// forget drops a thread whose earlier outputs the model may no longer see.
func (r *repeats) forget(thread string) {
	if r != nil {
		delete(r.threads, thread)
	}
}

func (i *item) writes() bool {
	switch i.Type {
	case "webSearch":
		return false
	case "commandExecution":
		if len(i.Actions) == 0 || strings.Contains(i.Command, ">") {
			return true
		}
		for _, action := range i.Actions {
			if action.Type != "read" && action.Type != "listFiles" && action.Type != "search" {
				return true
			}
		}
		return false
	}
	return true
}

func isTool(kind string) bool {
	switch kind {
	case "commandExecution", "fileChange", "webSearch", "mcpToolCall", "collabAgentToolCall", "dynamicToolCall":
		return true
	}
	return false
}

func (r *repeats) start(i *item) {
	if r == nil || !isTool(i.Type) || i.ID == "" || len(r.running) >= maxRunning {
		return
	}
	r.clock++
	r.running[i.ID] = started{r.clock, i.writes()}
}

// complete records a finished call and says whether it repeats an earlier one.
func (r *repeats) complete(thread string, i *item) *repeat {
	if r == nil || !isTool(i.Type) || i.ID == "" {
		return nil
	}
	r.clock++
	begin, seen := r.running[i.ID]
	delete(r.running, i.ID)
	if i.Status == "declined" {
		return nil // it did not run
	}
	now := span{begin.at, r.clock} // from 0 when its start was not seen
	if i.Type == "fileChange" {
		if i.Status == "completed" {
			r.edit = now
		}
		return nil
	}
	var answer *repeat
	// A person's own shell commands and input to a running one are not the
	// agent running a command.
	if i.Type == "commandExecution" && seen && i.ExitCode != nil && i.Command != "" &&
		(i.Source == "" || i.Source == "agent" || i.Source == "unifiedExecStartup") {
		command := &ranCommand{id: i.ID, span: now, known: i.Output != nil}
		if command.known {
			status := "ok"
			if *i.ExitCode != 0 {
				status = "failed"
			}
			command.output = r.sum(status, *i.Output)
		}
		commands := r.commands(thread)
		key := r.sum(i.Command, i.Cwd)
		if x := commands[key]; x != nil && x.end < now.start {
			answer = r.compare(x, command)
		}
		if len(commands) >= maxRepeatCommands && commands[key] == nil {
			oldest := key
			for k, c := range commands {
				if oldest == key || c.end < commands[oldest].end {
					oldest = k
				}
			}
			delete(commands, oldest)
		}
		commands[key] = command
	}
	if i.writes() {
		r.writers = [2]writer{{i.ID, now}, r.writers[0]}
	}
	return answer
}

func (r *repeats) compare(x, y *ranCommand) *repeat {
	answer := &repeat{Of: x.id}
	if x.known && y.known {
		same := x.output == y.output
		answer.Same = &same
	}
	yes, no := true, false
	if r.edit.start > x.end && r.edit.end < y.start {
		answer.Edited = &yes
		return answer
	}
	other := r.writers[0]
	if other.id == x.id {
		other = r.writers[1]
	}
	unknown := r.edit.end > x.start || other.end > x.start || len(r.running) >= maxRunning
	for _, run := range r.running {
		unknown = unknown || run.writes
	}
	if !unknown {
		answer.Edited = &no
	}
	return answer
}

func (r *repeats) commands(thread string) map[fingerprint]*ranCommand {
	commands := r.threads[thread]
	if commands == nil {
		commands = map[fingerprint]*ranCommand{}
		r.threads[thread] = commands
		r.recent = append(r.recent, thread)
		if len(r.recent) > maxRepeatThreads {
			if oldest := r.recent[0]; oldest != thread {
				delete(r.threads, oldest)
			}
			r.recent = r.recent[1:]
		}
	}
	return commands
}
