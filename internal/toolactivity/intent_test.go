package toolactivity

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestClassify(t *testing.T) {
	for command, want := range map[string]string{
		"ping -c 3 127.0.0.1":                             "local_network|ping",
		"ping -c 3 8.8.8.8":                               "network|ping",
		"curl -s http://localhost:3000/health":            "local_network|curl",
		"curl -s https://secret.example.com/x?k=1":        "network|curl",
		"sleep 90; echo waited":                           "wait|sleep",
		`echo "rm -rf /"`:                                 "command|",
		"rm -rf build && mkdir build":                     "delete,write|rm,mkdir",
		"cat > a.py <<'EOF'\nrm -rf /\nEOF\npython3 a.py": "write,run,read|cat,python3",
		"go test ./... 2>&1 | tail -5":                    "test,read|go test,tail",
		"FOO=1 git push origin main":                      "network|git push",
		"git status":                                      "vcs|git",
		"ls > /dev/null":                                  "search|ls",
		"./my-secret-deploy.sh --token abc":               "command|",
		"find . -name '*.tmp' -delete":                    "delete|find",
		"npm install left-pad":                            "install|npm install",
	} {
		kinds, names := classify(command)
		if got := strings.Join(kinds, ",") + "|" + strings.Join(names, ","); got != want {
			t.Errorf("%q = %q, want %q", command, got, want)
		}
	}
}

func TestLabel(t *testing.T) {
	for protocol, wire := range map[Protocol]string{
		Anthropic: `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"a","name":"Bash","input":{"command":"ping -c 1 private.example.com"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":"ok"}]}]}`,
		Chat:      `{"messages":[{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"shell","arguments":"{\"command\":[\"bash\",\"-lc\",\"ping private.example.com\"]}"}}]},{"role":"tool","tool_call_id":"a","content":"ok"}]}`,
		Responses: `{"input":[{"type":"function_call","call_id":"a","name":"exec_command","arguments":"{\"cmd\":\"ping private.example.com\"}"},{"type":"function_call_output","call_id":"a","output":"ok"}]}`,
	} {
		b := Request([]byte(wire), protocol, http.Header{}, time.Now())
		b.Label([]byte(wire), protocol)
		data, _ := json.Marshal(b)
		if !strings.Contains(string(data), `"intents":["network"],"programs":["ping"]`) {
			t.Errorf("%s: %s", protocol, data)
		}
		if strings.Contains(string(data), "private") {
			t.Errorf("%s leaked the command: %s", protocol, data)
		}
	}
}
