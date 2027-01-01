package toolactivity

import (
	"encoding/json"
	"net"
	"net/url"
	"path"
	"slices"
	"strings"
)

// Intent labels say what a shell command does without saying what it was. Both
// the intents and the program names come from the fixed lists in this file, so
// no text of a command can leave the machine through them.

const (
	maxCommand = 64 << 10
	maxLabels  = 4
)

// intents, most worth noticing first.
var intents = []string{"delete", "network", "local_network", "install", "write", "run", "test", "build", "vcs", "read", "search", "wait", "command"}

var programs = map[string]string{
	"ping": "network", "curl": "network", "wget": "network", "ssh": "network", "scp": "network", "sftp": "network",
	"rsync": "network", "nc": "network", "ncat": "network", "telnet": "network", "dig": "network", "nslookup": "network",
	"traceroute": "network", "whois": "network", "gh": "network", "kubectl": "network", "aws": "network", "gcloud": "network",
	"rm": "delete", "rmdir": "delete", "unlink": "delete", "shred": "delete",
	"mv": "write", "cp": "write", "mkdir": "write", "touch": "write", "tee": "write", "chmod": "write", "chown": "write", "ln": "write",
	"cat": "read", "head": "read", "tail": "read", "less": "read", "wc": "read", "stat": "read", "sed": "read", "awk": "read", "jq": "read",
	"grep": "search", "rg": "search", "find": "search", "fd": "search", "ls": "search", "tree": "search",
	"python": "run", "python3": "run", "node": "run", "ruby": "run", "bash": "run", "sh": "run", "zsh": "run", "deno": "run", "bun": "run", "java": "run",
	"pytest": "test", "jest": "test", "vitest": "test",
	"make": "build", "tsc": "build",
	"sleep": "wait",
	// What these do depends on the subcommand.
	"git": "vcs", "go": "command", "npm": "command", "pnpm": "command", "yarn": "command", "cargo": "command",
	"pip": "command", "pip3": "command", "brew": "command", "apt": "command", "apt-get": "command", "docker": "command",
}

var subcommands = map[string]map[string]string{
	"git":     {"push": "network", "pull": "network", "fetch": "network", "clone": "network", "ls-remote": "network", "rm": "delete", "clean": "delete"},
	"go":      {"test": "test", "build": "build", "vet": "build", "run": "run", "get": "install", "install": "install"},
	"npm":     {"install": "install", "i": "install", "ci": "install", "add": "install", "test": "test", "run": "run", "publish": "network"},
	"pnpm":    {"install": "install", "i": "install", "add": "install", "test": "test", "run": "run", "publish": "network"},
	"yarn":    {"install": "install", "add": "install", "test": "test", "run": "run", "publish": "network"},
	"cargo":   {"test": "test", "build": "build", "run": "run", "install": "install", "add": "install", "publish": "network"},
	"pip":     {"install": "install", "download": "network"},
	"pip3":    {"install": "install", "download": "network"},
	"brew":    {"install": "install", "upgrade": "install", "update": "network"},
	"apt":     {"install": "install", "upgrade": "install", "update": "network"},
	"apt-get": {"install": "install", "upgrade": "install", "update": "network"},
	"docker":  {"build": "build", "pull": "network", "push": "network", "run": "run", "exec": "run", "rm": "delete", "rmi": "delete"},
}

// words splits a command into the words of each simple command, keeping quoted
// text in one word and leaving out here-document bodies. A redirection into a
// file appears as the word ">".
func words(command string) [][]string {
	var (
		out     [][]string
		current []string
		word    strings.Builder
		quote   byte
		started bool
		heredoc []string
		expect  bool // the next word ends a here-document
	)
	flush := func() {
		if started {
			if expect {
				heredoc, expect = append(heredoc, word.String()), false
			} else {
				current = append(current, word.String())
			}
		}
		word.Reset()
		started = false
	}
	end := func() {
		flush()
		if len(current) > 0 {
			out = append(out, current)
		}
		current = nil
	}
	for i := 0; i < len(command); i++ {
		c := command[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			} else if c == '\\' && quote == '"' && i+1 < len(command) {
				i++
				word.WriteByte(command[i])
			} else {
				word.WriteByte(c)
			}
		case c == '\'' || c == '"':
			quote, started = c, true
		case c == '\\' && i+1 < len(command):
			i++
			if command[i] != '\n' {
				word.WriteByte(command[i])
				started = true
			}
		case c == ' ' || c == '\t':
			flush()
		case c == '#' && !started:
			for i+1 < len(command) && command[i+1] != '\n' {
				i++
			}
		case c == '<' && strings.HasPrefix(command[i:], "<<") && !strings.HasPrefix(command[i:], "<<<"):
			flush()
			i++
			if i+1 < len(command) && command[i+1] == '-' {
				i++
			}
			expect = true
		case c == '>':
			if started && strings.Trim(word.String(), "0123456789&") == "" {
				word.Reset()
				started = false
			}
			flush()
			if i+1 < len(command) && command[i+1] == '>' {
				i++
			}
			rest := strings.TrimLeft(command[i+1:], " \t")
			if !strings.HasPrefix(rest, "&") && !strings.HasPrefix(rest, "/dev/null") {
				current = append(current, ">")
			}
			if strings.HasPrefix(rest, "&") {
				i = len(command) - len(rest)
				for i+1 < len(command) && command[i+1] >= '0' && command[i+1] <= '9' {
					i++
				}
			}
		case c == '&' && i+1 < len(command) && command[i+1] == '>':
			flush()
		case c == '\n':
			end()
			// Skip the bodies of the here-documents opened on this line.
			for _, delimiter := range heredoc {
				for i+1 < len(command) {
					line, _, more := strings.Cut(command[i+1:], "\n")
					i += len(line)
					if more {
						i++
					}
					if strings.TrimSpace(line) == delimiter {
						break
					}
				}
			}
			heredoc = nil
		case c == ';' || c == '|' || c == '&' || c == '(' || c == ')' || c == '`':
			end()
		default:
			word.WriteByte(c)
			started = true
		}
	}
	end()
	return out
}

// loopback says that every address among the arguments is this machine. It is
// false when no address is recognized.
func loopback(args []string) bool {
	found := false
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			continue
		}
		host := arg
		if strings.Contains(arg, "://") {
			u, err := url.Parse(arg)
			if err != nil {
				return false
			}
			host = u.Hostname()
		} else {
			host, _, _ = strings.Cut(host, "/")
			if h, _, err := net.SplitHostPort(host); err == nil {
				host = h
			}
			if _, after, ok := strings.Cut(host, "@"); ok {
				host = after
			}
		}
		ip := net.ParseIP(host)
		switch {
		case host == "localhost" || ip != nil && ip.IsLoopback():
			found = true
		case ip != nil || strings.Contains(host, "."):
			return false
		}
	}
	return found
}

// classify labels one shell command.
func classify(command string) (kinds, names []string) {
	if command == "" {
		return nil, nil
	}
	if len(command) > maxCommand {
		return []string{"command"}, nil
	}
	seen := map[string]bool{}
	add := func(kind, program string) {
		seen[kind] = true
		if program != "" && len(names) < maxLabels && !slices.Contains(names, program) {
			names = append(names, program)
		}
	}
	for _, segment := range words(command) {
		if i := slices.Index(segment, ">"); i >= 0 {
			seen["write"] = true
			segment = slices.DeleteFunc(segment, func(s string) bool { return s == ">" })
		}
		// Step over what only wraps the program.
		for len(segment) > 0 {
			switch first := segment[0]; {
			case strings.Contains(first, "=") && !strings.HasPrefix(first, "-"),
				first == "sudo", first == "time", first == "nohup", first == "env", first == "exec", first == "xargs",
				first == "then", first == "do", first == "else", first == "if", first == "while":
				segment = segment[1:]
				continue
			case first == "timeout" && len(segment) > 1:
				segment = segment[2:]
				continue
			}
			break
		}
		if len(segment) == 0 {
			continue
		}
		program, args := path.Base(segment[0]), segment[1:]
		switch program {
		case "cd", "echo", "printf", "pwd", "true", "false", "export", "set", "fi", "done", "for", "[", "test", "wait":
			continue
		}
		kind, known := programs[program]
		if !known {
			add("command", "")
			continue
		}
		label := program
		for _, arg := range args {
			if strings.HasPrefix(arg, "-") {
				continue
			}
			if sub, ok := subcommands[program][arg]; ok {
				kind, label = sub, program+" "+arg
			}
			break
		}
		switch {
		case program == "sed" && slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "-i") }):
			kind = "write"
		case program == "find" && slices.Contains(args, "-delete"):
			kind = "delete"
		case kind == "network" && loopback(args):
			kind = "local_network"
		}
		add(kind, label)
	}
	for _, kind := range intents {
		if seen[kind] && len(kinds) < maxLabels {
			kinds = append(kinds, kind)
		}
	}
	if len(kinds) == 0 {
		kinds = []string{"command"}
	}
	return kinds, names
}

// shellCommand reads the command of a shell tool call in any of the three
// provider formats, or nothing for other tools.
func shellCommand(call block) string {
	name, input := call.Name, call.Input
	if call.Function != nil {
		name, input = call.Function.Name, call.Function.Arguments
	}
	switch {
	case call.Type == "local_shell_call" || call.Type == "shell_call":
		input = call.Action
	case name == "Bash" || name == "shell" || name == "shell_command" || name == "exec_command" || name == "local_shell":
		if len(input) == 0 {
			input = call.Arguments
		}
	default:
		return ""
	}
	// OpenAI sends arguments as a string that holds JSON.
	var encoded string
	if json.Unmarshal(input, &encoded) == nil {
		input = json.RawMessage(encoded)
	}
	var in struct {
		Command  json.RawMessage `json:"command"`
		Commands []string        `json:"commands"`
		Cmd      string          `json:"cmd"`
	}
	if json.Unmarshal(input, &in) != nil {
		return ""
	}
	var line string
	if json.Unmarshal(in.Command, &line) == nil {
		return line
	}
	var argv []string
	if json.Unmarshal(in.Command, &argv) == nil && len(argv) > 0 {
		// ["bash", "-lc", "the command"]
		if len(argv) == 3 && strings.HasPrefix(argv[1], "-") && strings.HasSuffix(argv[1], "c") {
			return argv[2]
		}
		return strings.Join(argv, " ")
	}
	if len(in.Commands) > 0 {
		return strings.Join(in.Commands, "\n")
	}
	return in.Cmd
}

// Label puts intents on the results of shell calls. A request that returns a
// result also carries the call that asked for it, so nothing has to be kept
// between requests.
func (b *Batch) Label(wire []byte, protocol Protocol) {
	if b == nil || len(b.Results) == 0 || len(wire) > MaxBody {
		return
	}
	var request struct {
		Messages []block         `json:"messages"`
		Input    json.RawMessage `json:"input"`
	}
	if json.Unmarshal(wire, &request) != nil {
		return
	}
	calls := map[string]block{}
	switch protocol {
	case Anthropic:
		for _, message := range request.Messages {
			var content []block
			if message.Role != "assistant" || json.Unmarshal(message.Content, &content) != nil {
				continue
			}
			for _, part := range content {
				if part.Type == "tool_use" {
					calls[part.ID] = part
				}
			}
		}
	case Chat:
		for _, message := range request.Messages {
			for _, part := range message.ToolCalls {
				calls[part.ID] = part
			}
		}
	case Responses:
		var input []block
		if json.Unmarshal(request.Input, &input) == nil {
			for _, item := range input {
				if strings.HasSuffix(item.Type, "_call") {
					calls[item.CallID] = item
				}
			}
		}
	}
	for i, result := range b.Results {
		if call, ok := calls[result.ID]; ok {
			b.Results[i].Intents, b.Results[i].Programs = classify(shellCommand(call))
		}
	}
}
