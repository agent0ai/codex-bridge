package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pelletier/go-toml/v2"
	"go.yaml.in/yaml/v3"
)

func decode(t *testing.T, s string) object {
	t.Helper()
	var o object
	if err := json.Unmarshal([]byte(s), &o); err != nil {
		t.Fatal(err)
	}
	return o
}

func TestMissingEditorShowsConfigPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "my config.toml")
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", filepath.Join(t.TempDir(), "missing-editor"))
	err := run([]string{"--config", path, "edit"})
	if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "VISUAL/EDITOR") {
		t.Fatalf("missing config path or editor guidance: %v", err)
	}
}

func TestInitAndEditCreateConfig(t *testing.T) {
	for _, extension := range []string{".yaml", ".toml"} {
		for _, command := range []string{"init", "edit"} {
			t.Run(command+extension, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "new directory", "config"+extension)
				editor := filepath.Join(dir, "editor")
				if err := os.WriteFile(editor, []byte("#!/bin/sh\n[ -s \"$1\" ] || exit 42\nprintf '\\n# edited\\n' >> \"$1\"\n"), 0700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("VISUAL", "")
				t.Setenv("EDITOR", editor)
				if err := run([]string{"--config", path, command}); err != nil {
					t.Fatal(err)
				}
				c, err := loadConfig(path)
				if err != nil || len(c.Models) != 1 || c.Models[0].Name != "a0-deepseek" || c.Models[0].Model != "deepseek-v4-1-flash" || c.Models[0].ContextWindow != 1048576 || c.Models[0].Vision || c.Models[0].APIKey != "..." || c.Models[0].APIKeyEnv != "" || !sameJSON(c.Models[0].DropParams, []string{"reasoning_effort"}) {
					t.Fatal("wrong initial config:", err)
				}
				info, err := os.Stat(path)
				if err != nil || info.Mode().Perm() != 0600 {
					t.Fatal("config permissions are not private:", err)
				}
				before, _ := os.ReadFile(path)
				if command == "edit" && !bytes.Contains(before, []byte("# edited")) {
					t.Fatal("editor did not open the initialized config")
				}
				if err := run([]string{"--config", path, "init"}); !os.IsExist(err) {
					t.Fatal("init did not reject an existing config:", err)
				}
				after, _ := os.ReadFile(path)
				if !bytes.Equal(before, after) {
					t.Fatal("init overwrote an existing config")
				}
				if err := run([]string{"--config", path, "edit"}); err != nil {
					t.Fatal(err)
				}
				after, _ = os.ReadFile(path)
				if !bytes.Equal(after, append(before, []byte("\n# edited\n")...)) {
					t.Fatal("edit replaced existing config contents")
				}
			})
		}
	}
}

func TestExampleEnvironmentKeyAlternative(t *testing.T) {
	data := bytes.Replace(example, []byte(`api_key: "..."`), []byte(`# api_key: "..."`), 1)
	data = bytes.Replace(data, []byte("# api_key_env: AGENT_ZERO_API_KEY"), []byte("api_key_env: AGENT_ZERO_API_KEY"), 1)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_ZERO_API_KEY", "test-environment-key")
	c, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if key, err := c.Models[0].key(); err != nil || key != "test-environment-key" || c.Models[0].APIKey != "" {
		t.Fatal("commented alternative does not load the environment key:", err)
	}
}

func TestStartAndSyncRequireInitializedConfig(t *testing.T) {
	for _, command := range []string{"start", "restart", "sync", "update"} {
		t.Run(command, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "uninitialized")
			if err := run([]string{"--config", filepath.Join(dir, "config.yaml"), command}); !os.IsNotExist(err) {
				t.Fatal("missing config was not rejected:", err)
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Fatal("command created files before initialization:", err)
			}
		})
	}
}

func TestEditorSelection(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, visual, editor, want string
		installed                  []string
	}{
		{name: "prefer micro", installed: []string{"vi", "nano", "micro", "editor"}, want: "micro"},
		{name: "fall back to nano", installed: []string{"vim", "nano"}, want: "nano"},
		{name: "vim before vi", installed: []string{"vi", "vim"}, want: "vim"},
		{name: "system alternative", installed: []string{"vi", "editor"}, want: "editor"},
		{name: "vi last", installed: []string{"vi"}, want: "vi"},
		{name: "VISUAL overrides EDITOR", installed: []string{"micro", "nano", "vim"}, visual: "nano --view", editor: "vim", want: "nano\n--view"},
		{name: "EDITOR overrides detection", installed: []string{"micro", "vim"}, editor: "vim -f", want: "vim\n-f"},
		{name: "none installed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			if err := os.Symlink(sh, filepath.Join(bin, "sh")); err != nil {
				t.Fatal(err)
			}
			for _, name := range tc.installed {
				if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nprintf '%s\\n' \"${0##*/}\" \"$@\"\n"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", bin)
			t.Setenv("VISUAL", tc.visual)
			t.Setenv("EDITOR", tc.editor)
			path := filepath.Join(t.TempDir(), "my config.toml")
			cmd, err := editorCommand(path)
			if tc.want == "" {
				if err == nil {
					t.Fatal("expected no editor error")
				}
				if err := run([]string{"--config", path, "edit"}); err == nil || !strings.Contains(err.Error(), path) {
					t.Fatalf("missing config path: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			output, err := cmd.Output()
			if err != nil || string(output) != tc.want+"\n"+path+"\n" {
				t.Fatalf("selected editor/arguments: %q, error: %v", output, err)
			}
		})
	}
}

func TestConversationTranslation(t *testing.T) {
	req := decode(t, `{"model":"alias","instructions":"system guidance","tools":[{"type":"namespace","name":"repo","tools":[{"type":"function","name":"read","parameters":{"type":"object"}}]},{"type":"custom","name":"apply_patch","description":"patch"}],"input":[{"role":"developer","content":[{"type":"input_text","text":"developer guidance"}]},{"role":"user","content":[{"type":"input_text","text":"look"},{"type":"input_image","image_url":"data:image/png;base64,AA","detail":"original"}]},{"type":"reasoning","summary":[{"type":"summary_text","text":"consider"}]},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Checking"}]},{"type":"function_call","namespace":"repo","name":"read","call_id":"c1","arguments":"{}"},{"type":"custom_tool_call","name":"apply_patch","call_id":"c2","input":"*** Begin Patch\n*** End Patch"},{"type":"function_call_output","call_id":"c1","output":"file"},{"type":"custom_tool_call_output","call_id":"c2","output":"OK"},{"role":"user","content":"next"}],"text":{"format":{"type":"json_schema","name":"result","schema":{"type":"object"},"strict":true}}}`)
	chat, names, err := toChat(req)
	if err != nil {
		t.Fatal(err)
	}
	messages := arr(chat["messages"])
	if len(messages) != 7 {
		t.Fatalf("messages: %#v", messages)
	}
	a := obj(messages[3])
	if len(arr(a["tool_calls"])) != 2 || a["reasoning_content"] != "consider" || a["content"] != "Checking" {
		t.Fatalf("assistant: %#v", a)
	}
	alias := str(obj(obj(arr(chat["tools"])[0])["function"])["name"])
	if names[alias].Namespace != "repo" {
		t.Fatal(names)
	}
	if obj(obj(chat["response_format"])["json_schema"])["name"] != "result" {
		t.Fatal(chat)
	}
	image := obj(arr(obj(messages[2])["content"])[1])
	if obj(image["image_url"])["detail"] != "high" {
		t.Fatal(image)
	}
}

func TestAdditionalToolsHistory(t *testing.T) {
	req := decode(t, `{"model":"alias","tools":[{"type":"namespace","name":"functions","tools":[{"type":"function","name":"exec_command","description":"Current shell tool","parameters":{"type":"object"}},{"type":"custom","name":"apply_patch"}]}],"input":[{"role":"user","content":"continue"},{"type":"custom_tool_call","namespace":"functions","name":"exec","call_id":"old","input":"text(await tools.exec_command({cmd: 'pwd'}))"},{"type":"custom_tool_call_output","call_id":"old","output":"/workspace"},{"type":"function_call","namespace":"functions","name":"exec_command","call_id":"current","arguments":"{}"},{"type":"function_call_output","call_id":"current","output":"done"}]}`)
	oldCatalog := decode(t, `{"type":"additional_tools","id":"at_saved","role":"developer","tools":[{"type":"namespace","name":"functions","tools":[{"type":"custom","name":"exec"},{"type":"function","name":"exec_command","description":"Old schema","parameters":{"type":"object","required":["old"]}}]},{"type":"web_search"}]}`)
	for _, empty := range []bool{false, true} {
		t.Run(fmt.Sprintf("empty-current-tools=%t", empty), func(t *testing.T) {
			current := object{"model": req["model"], "tools": req["tools"], "input": req["input"]}
			if empty {
				current["tools"] = []any{}
			}
			want, wantNames, err := toChat(current)
			if err != nil {
				t.Fatal(err)
			}
			// Catalog snapshots can appear at the prefix or between calls and results.
			input := []any{oldCatalog}
			for _, item := range arr(req["input"]) {
				input = append(input, item, oldCatalog)
			}
			current["input"] = input
			before, _ := json.Marshal(current)
			got, names, err := toChat(current)
			if err != nil {
				t.Fatal(err)
			}
			if !sameJSON(got, want) || !sameJSON(names, wantNames) {
				t.Fatal("historical catalogs changed current tools or conversation replay")
			}
			after, _ := json.Marshal(current)
			if !bytes.Equal(before, after) {
				t.Fatal("translation mutated the saved history")
			}
		})
	}
}

func TestToolOptionsWithoutCallableTools(t *testing.T) {
	for _, definitions := range []string{`null`, `[]`, `[{"type":"web_search"}]`} {
		for _, choice := range []string{"auto", "none"} {
			req := decode(t, `{"input":"summarize","tools":`+definitions+`,"tool_choice":"`+choice+`","parallel_tool_calls":false}`)
			chat, _, err := toChat(req)
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"tools", "tool_choice", "parallel_tool_calls"} {
				if _, ok := chat[key]; ok {
					t.Fatalf("forwarded %s without callable tools: %v", key, chat)
				}
			}
		}
	}
	for _, choice := range []string{`"auto"`, `"none"`, `"required"`, `{"type":"custom","namespace":"functions","name":"apply_patch"}`} {
		req := decode(t, `{"input":"edit","tools":[{"type":"namespace","name":"functions","tools":[{"type":"custom","name":"apply_patch"}]}],"tool_choice":`+choice+`,"parallel_tool_calls":false}`)
		chat, _, err := toChat(req)
		if err != nil {
			t.Fatal(err)
		}
		want := req["tool_choice"]
		if obj(want) != nil {
			want = object{"type": "function", "function": object{"name": toolName("functions", "apply_patch")}}
		}
		if len(arr(chat["tools"])) != 1 || !sameJSON(chat["tool_choice"], want) || chat["parallel_tool_calls"] != false {
			t.Fatal("lost tool options for a callable tool:", chat)
		}
	}
}

func TestRejectLossyInputs(t *testing.T) {
	for _, s := range []string{
		`{"previous_response_id":"r","input":[]}`,
		`{"input":[{"type":"function_call_output","call_id":"missing","output":"hi"}]}`,
		`{"input":[{"type":"function_call","name":"x","call_id":"c","arguments":"{}"}]}`,
		`{"input":[{"role":"user","content":[{"type":"input_file","file_id":"file"}]}]}`,
		`{"tools":[{"type":"computer_use"}]}`,
		`{"input":[{"type":"additional_tools","tools":[{"type":"function","name":"read"}]}]}`,
		`{"tools":null,"input":[{"type":"additional_tools","tools":[]}]}`,
		`{"tools":{},"input":[{"type":"additional_tools","tools":[]}]}`,
		`{"tools":[],"input":[{"type":"unknown_future_item"}]}`,
		`{"input":"hi","tools":[],"tool_choice":"required"}`,
		`{"input":"hi","tools":[],"tool_choice":{"type":"function","name":"read"}}`,
		`{"input":"hi","tools":[{"type":"web_search"}],"tool_choice":"required"}`,
	} {
		if _, _, err := toChat(decode(t, s)); err == nil {
			t.Fatalf("accepted %s", s)
		}
	}
}

func streamFixture(chunks ...string) string {
	var b strings.Builder
	for _, s := range chunks {
		fmt.Fprintf(&b, ": heartbeat\r\ndata: %s\r\n\r\n", s)
	}
	return b.String()
}

func TestStreamToolsReasoningUsageAndReplay(t *testing.T) {
	fixture := streamFixture(
		`{"choices":[{"index":0,"delta":{"reasoning_content":"Think","content":"Hi"}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"c2","function":{"name":"apply_","arguments":"{\"input\":"}},{"index":0,"id":"c1","function":{"name":"read","arguments":"{"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"name":"patch","arguments":"\"patch\"}"}},{"index":0,"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}`,
		`{"choices":[],"usage":{"prompt_tokens":12,"completion_tokens":8,"total_tokens":20,"prompt_tokens_details":{"cached_tokens":4},"completion_tokens_details":{"reasoning_tokens":3}}}`, `[DONE]`)
	w := httptest.NewRecorder()
	up := &http.Response{Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(fixture))}
	err := translateResponse(w, up, true, "alias", toolMap{"read": {"read", "ns", false}, "apply_patch": {"apply_patch", "", true}})
	if err != nil {
		t.Fatal(err)
	}
	var events []object
	if err = readSSE(w.Body, func(b []byte) error {
		var e object
		if err := json.Unmarshal(b, &e); err != nil {
			return err
		}
		events = append(events, e)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for i, e := range events {
		if int(number(e["sequence_number"])) != i {
			t.Fatal(e)
		}
	}
	last := events[len(events)-1]
	if last["type"] != "response.completed" {
		t.Fatal(last)
	}
	response := obj(last["response"])
	output := arr(response["output"])
	if len(output) != 4 || obj(output[2])["namespace"] != "ns" || obj(output[3])["input"] != "patch" {
		t.Fatal(output)
	}
	if obj(response["usage"])["total_tokens"] != float64(20) {
		t.Fatal(response)
	}
	replay := append(output, object{"type": "function_call_output", "call_id": "c1", "output": "contents"}, object{"type": "custom_tool_call_output", "call_id": "c2", "output": "patched"})
	chat, _, err := toChat(object{"input": replay})
	if err != nil {
		t.Fatal(err)
	}
	a := obj(arr(chat["messages"])[0])
	if a["reasoning_content"] != "Think" || len(arr(a["tool_calls"])) != 2 {
		t.Fatal(chat)
	}
}

func TestIncompleteStreamCannotExecuteTool(t *testing.T) {
	for _, finish := range []string{"", `,"finish_reason":"length"`} {
		fixture := streamFixture(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c","function":{"name":"run","arguments":"{}"}}]}`+finish+`}]}`, `[DONE]`)
		w := httptest.NewRecorder()
		up := &http.Response{Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(fixture))}
		if err := translateResponse(w, up, true, "model", toolMap{"run": {"run", "", false}}); err == nil {
			t.Fatal("accepted truncated stream")
		}
		if strings.Contains(w.Body.String(), `"type":"function_call"`) || !strings.Contains(w.Body.String(), "response.failed") {
			t.Fatal(w.Body.String())
		}
	}
}

func TestNonStreamingProvider(t *testing.T) {
	w := httptest.NewRecorder()
	up := &http.Response{Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`))}
	if err := translateResponse(w, up, false, "alias", nil); err != nil {
		t.Fatal(err)
	}
	if decode(t, w.Body.String())["status"] != "completed" {
		t.Fatal(w.Body.String())
	}
}

func mockBundledCatalog(t *testing.T, catalog string) string {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\n[ \"$*\" = 'debug models --bundled' ] || exit 1\nprintf . >> \"$TEST_CODEX_CATALOG_CALLS\"\nprintf '%s' \"$TEST_CODEX_CATALOG\"\n"
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("TEST_CODEX_CATALOG", catalog)
	calls := filepath.Join(dir, "catalog-calls")
	t.Setenv("TEST_CODEX_CATALOG_CALLS", calls)
	return calls
}

func TestRoutesNeverLeakSubscriptionCredentials(t *testing.T) {
	mockBundledCatalog(t, `{"models":[{"slug":"builtin"}]}`)
	path := filepath.Join(t.TempDir(), "config.yaml")
	config := `listen: 127.0.0.1:8787
models:
  - name: custom
    model: remote-id
    base_url: https://provider.example/v1
    api: chat
    api_key: provider-secret
    params:
      temperature: 0.25
      vendor:
        thinking: false
`
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	b := newBridge(path, "local-secret")
	calls := 0
	b.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		raw, _ := io.ReadAll(r.Body)
		if r.URL.Host == "provider.example" {
			if r.Header.Get("Authorization") != "Bearer provider-secret" || r.Header.Get("ChatGPT-Account-ID") != "" || r.Header.Get("X-Codex-Bridge-Token") != "" {
				t.Fatalf("leaked headers: %v", r.Header)
			}
			body := decode(t, string(raw))
			if body["model"] != "remote-id" || body["temperature"] != 0.25 || obj(body["vendor"])["thinking"] != false {
				t.Fatal(body)
			}
			if body["tools"] != nil || !sameJSON(body["messages"], []any{object{"role": "user", "content": "hi"}}) {
				t.Fatal("historical tools leaked into the Chat request")
			}
			if _, ok := body["tool_choice"]; ok {
				t.Fatal("provider rejects tool_choice without tools")
			}
			if _, ok := body["parallel_tool_calls"]; ok {
				t.Fatal("provider rejects parallel_tool_calls without tools")
			}
		} else {
			if r.URL.String() != "https://chatgpt.com/backend-api/codex/responses" || r.Header.Get("Authorization") != "Bearer subscription-secret" || r.Header.Get("ChatGPT-Account-ID") != "account" || r.Header.Get("X-Codex-Bridge-Token") != "" {
				t.Fatalf("wrong subscription route: %v %v", r.URL, r.Header)
			}
			if obj(arr(decode(t, string(raw))["input"])[0])["type"] != "additional_tools" {
				t.Fatal("subscription request lost its Responses Lite catalog")
			}
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"OK"},"finish_reason":"stop"}]}`))}, nil
	})
	for _, model := range []string{"custom", "builtin"} {
		req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"`+model+`","tools":[],"tool_choice":"auto","parallel_tool_calls":false,"input":[{"type":"additional_tools","role":"developer","tools":[{"type":"custom","name":"exec"}]},{"role":"user","content":"hi"}]}`))
		req.Header.Set("X-Codex-Bridge-Token", "local-secret")
		req.Header.Set("Authorization", "Bearer subscription-secret")
		req.Header.Set("ChatGPT-Account-ID", "account")
		w := httptest.NewRecorder()
		b.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	if calls != 2 {
		t.Fatal(calls)
	}
	for _, origin := range []string{"", "https://evil.example"} {
		req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"custom"}`))
		if origin != "" {
			req.Header.Set("Origin", origin)
			req.Header.Set("X-Codex-Bridge-Token", "local-secret")
		}
		w := httptest.NewRecorder()
		b.ServeHTTP(w, req)
		if w.Code != 401 && w.Code != 403 {
			t.Fatal(w.Code)
		}
	}
	if calls != 2 {
		t.Fatal("unauthorized upstream request")
	}
}

func TestUnknownEndpointsPassThroughToOpenAI(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // Passthrough does not need the Codex catalog.
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("models: []\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	if _, err := gz.Write([]byte(`{"future":"payload"}`)); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	for _, account := range []string{"", "account"} {
		base := "https://api.openai.com/v1"
		if account != "" {
			base = "https://chatgpt.com/backend-api/codex"
		}
		for _, tc := range []struct {
			name, method, path, suffix, contentType, encoding, body string
			status                                                  int
		}{
			{"image generation", "POST", "/v1/images/generations", "/images/generations", "application/json", "", `{"model":"image-model-outside-catalog","prompt":"test"}`, 200},
			{"image edit", "POST", "/v1/images/edits", "/images/edits", "multipart/form-data; boundary=image", "", "--image\r\nContent-Disposition: form-data; name=\"image\"; filename=\"input.png\"\r\nContent-Type: image/png\r\n\r\n\x00\xff\x89PNG\r\n--image--\r\n", 201},
			{"compressed future tool", "PATCH", "/v1/future%2ftool?x=1&x=2&literal=a;b&path=a%2Fb", "/future%2ftool?x=1&x=2&literal=a;b&path=a%2Fb", "application/json", "gzip", compressed.String(), 202},
			{"download", "GET", "/v1/files/file%2Fid/content", "/files/file%2Fid/content", "", "", "", 200},
			{"delete", "DELETE", "/v1/files/file-id", "/files/file-id", "", "", "", 200},
			{"unversioned", "PUT", "/future/tool", "/future/tool", "application/octet-stream", "", "\x00\xff", 200},
			{"different prefix", "GET", "/v10/tool", "/v10/tool", "", "", "", 200},
			{"untrusted request host", "GET", "https://untrusted.example/v1/tool", "/tool", "", "", "", 200},
			{"upstream unauthorized", "GET", "/v1/tool", "/tool", "", "", "", 401},
			{"upstream forbidden", "GET", "/v1/tool", "/tool", "", "", "", 403},
			{"upstream missing endpoint", "GET", "/v1/tool", "/tool", "", "", "", 404},
			{"rate limited", "GET", "/v1/tool", "/tool", "", "", "", 429},
			{"redirect", "GET", "/v1/tool", "/tool", "", "", "", 307},
		} {
			t.Run(account+"/"+tc.name, func(t *testing.T) {
				b := newBridge(path, "local-secret")
				calls := 0
				response := "data: upstream event\n\n\x00\xff"
				b.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls++
					if r.Method != tc.method || r.URL.String() != base+tc.suffix || (r.Host != "" && r.Host != r.URL.Host) {
						t.Fatal("wrong upstream request:", r.Method, r.URL, r.Host)
					}
					var raw []byte
					if r.Body != nil {
						var err error
						raw, err = io.ReadAll(r.Body)
						if err != nil {
							t.Fatal(err)
						}
					}
					if string(raw) != tc.body || r.ContentLength != int64(len(tc.body)) {
						t.Fatal("changed request body or length:", r.ContentLength)
					}
					for key, want := range map[string]string{
						"Authorization": "Bearer openai-secret", "ChatGPT-Account-ID": account,
						"Content-Type": tc.contentType, "Content-Encoding": tc.encoding, "X-Request-ID": "request-id",
						"X-Codex-Bridge-Token": "", "Cookie": "", "Connection": "", "X-Hop": "",
					} {
						if r.Header.Get(key) != want {
							t.Fatalf("incorrect upstream header %s: %q", key, r.Header.Get(key))
						}
					}
					return &http.Response{StatusCode: tc.status, Header: http.Header{
						"Content-Type": {"text/event-stream"}, "X-Request-Id": {"upstream-id"}, "Retry-After": {"7"}, "Location": {"https://other.example/redirect"},
					}, Body: io.NopCloser(strings.NewReader(response))}, nil
				})
				r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
				r.Header.Set("X-Codex-Bridge-Token", "local-secret")
				r.Header.Set("Authorization", "Bearer openai-secret")
				r.Header.Set("ChatGPT-Account-ID", account)
				r.Header.Set("Content-Type", tc.contentType)
				r.Header.Set("Content-Encoding", tc.encoding)
				r.Header.Set("X-Request-ID", "request-id")
				r.Header.Set("Cookie", "private=cookie")
				r.Header.Set("Connection", "X-Hop")
				r.Header.Set("X-Hop", "private")
				w := httptest.NewRecorder()
				b.ServeHTTP(w, r)
				if calls != 1 || w.Code != tc.status || w.Body.String() != response || !w.Flushed {
					t.Fatal("changed upstream response:", calls, w.Code, w.Body.String(), w.Flushed)
				}
				for key, want := range map[string]string{"Content-Type": "text/event-stream", "X-Request-ID": "upstream-id", "Retry-After": "7", "Location": "https://other.example/redirect"} {
					if w.Header().Get(key) != want {
						t.Fatalf("changed response header %s: %q", key, w.Header().Get(key))
					}
				}
			})
		}
	}
}

func TestUnknownEndpointsRequireAuthentication(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("models: []\n"), 0600); err != nil {
		t.Fatal(err)
	}
	b := newBridge(path, "local-secret")
	b.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Fatal("unauthorized upstream request:", r.URL)
		return nil, nil
	})
	for _, tc := range []struct {
		token, auth, origin string
		status              int
	}{
		{"", "Bearer secret", "", 401},
		{"wrong", "Bearer secret", "", 401},
		{"local-secret", "", "", 401},
		{"local-secret", "Bearer secret", "https://browser.example", 403},
	} {
		r := httptest.NewRequest("POST", "/v1/images/generations", strings.NewReader(`{}`))
		r.Header.Set("X-Codex-Bridge-Token", tc.token)
		r.Header.Set("Authorization", tc.auth)
		r.Header.Set("Origin", tc.origin)
		w := httptest.NewRecorder()
		b.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatal(w.Code, w.Body.String())
		}
	}
}

func TestNativeHostedToolsPassThrough(t *testing.T) {
	mockBundledCatalog(t, `{"models":[{"slug":"builtin"}]}`)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("models: []\n"), 0600); err != nil {
		t.Fatal(err)
	}
	const request = `{"model":"builtin","stream":true,"tools":[{"type":"web_search","search_context_size":"high"},{"type":"image_generation","size":"1024x1024"},{"type":"future_hosted_tool","option":true}],"tool_choice":"auto","input":[{"role":"user","content":"search and draw"},{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","query":"test"}},{"type":"image_generation_call","id":"ig_1","status":"completed","result":"AA=="}]}`
	const response = "event: response.web_search_call.completed\ndata: {\"item_id\":\"ws_1\"}\n\nevent: response.image_generation_call.completed\ndata: {\"item_id\":\"ig_1\"}\n\n"
	for _, account := range []string{"", "account"} {
		b := newBridge(path, "local-secret")
		calls := 0
		b.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			raw, err := io.ReadAll(r.Body)
			if err != nil || !sameJSON(decode(t, string(raw)), decode(t, request)) {
				t.Fatal("changed native hosted tools or history:", err, string(raw))
			}
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(response))}, nil
		})
		r := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(request))
		r.Header.Set("X-Codex-Bridge-Token", "local-secret")
		r.Header.Set("Authorization", "Bearer openai-secret")
		r.Header.Set("ChatGPT-Account-ID", account)
		w := httptest.NewRecorder()
		b.ServeHTTP(w, r)
		if calls != 1 || w.Code != 200 || w.Body.String() != response || !w.Flushed {
			t.Fatal("changed hosted tool events:", calls, w.Code, w.Body.String())
		}
	}
}

func TestConfigEditPreservesUnrelatedSettings(t *testing.T) {
	original := []byte("# user comment\nmodel_provider = '''original''' # trailing\nmodel_catalog_json = \"/tmp/models\"\nmodel = \"gpt-5.5\"\n[projects.\"/tmp/x\"]\ntrust_level = \"trusted\"\n")
	got, values, err := removeRootStrings(original, map[string]bool{"model_provider": true, "model_catalog_json": true})
	if err != nil {
		t.Fatal(err)
	}
	if values["model_provider"] != "original" || values["model_catalog_json"] != "/tmp/models" {
		t.Fatal(values)
	}
	var parsed object
	if err = toml.Unmarshal(got, &parsed); err != nil {
		t.Fatal(err, string(got))
	}
	if parsed["model"] != "gpt-5.5" || !bytes.Contains(got, []byte("# trailing")) {
		t.Fatal(string(got))
	}
}

func TestConfigValidation(t *testing.T) {
	for _, contents := range []string{
		`listen: 0.0.0.0:8787`, `listen: localhost:8787`, `unknown: true`,
		`models: [{name: x, base_url: "https://user:pass@example.com", api: chat}]`,
		`models: [{name: x, base_url: "https://example.com/v1", api: chat, params: {stream: false}}]`,
		`models: [{name: x, base_url: "https://example.com/v1", api: chat, typo: true}]`,
		`models: [{name: x, base_url: "https://example.com/v1", api: chat, unknown_endpoints: typo}]`,
		"listen: 127.0.0.1:8787\nlisten: 127.0.0.1:8788\n",
		"listen: 127.0.0.1:8787\n---\nmodels: []\n",
		`models: [{name: x, base_url: "https://example.com/v1", api: chat, params: {vendor: {1: invalid}}}]`,
		`models: [{name: x, base_url: "https://example.com/v1", api: chat, params: {temperature: .nan}}]`,
	} {
		p := filepath.Join(t.TempDir(), "config")
		_ = os.WriteFile(p, []byte(contents), 0600)
		if _, err := loadConfig(p); err == nil {
			t.Fatalf("accepted %s", contents)
		}
	}
}

func TestYAMLAndLegacyConfigPreserveValues(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, "config.toml")
	data := "listen='127.0.0.1:8787'\n[[models]]\nname='custom'\napi='chat'\nunknown_endpoints='native'\nbase_url='https://example.com/v1'\napi_key='private-key'\n[models.params]\ntemperature=0.2\nlabels=['on','off']\n[models.params.vendor]\nthinking=false\n"
	if err := os.WriteFile(legacy, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	want, err := loadConfig(legacy)
	if err != nil {
		t.Fatal(err)
	}
	b, err := yaml.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := loadConfig(path)
	if err != nil || !sameJSON(got, want) {
		t.Fatalf("migration changed config values: %v", err)
	}
	if c, err := loadConfig("config.example.yaml"); err != nil || len(c.Models) != 1 || c.Models[0].Name != "a0-deepseek" || c.Models[0].APIKey != "..." {
		t.Fatalf("example config invalid: %v", err)
	}
}

func diskSyncReason(t *testing.T, path string, c Config) string {
	t.Helper()
	reason, err := codexConfigStatus(path, c)
	if err != nil {
		t.Fatal(err)
	}
	return reason
}

func TestSyncForce(t *testing.T) {
	for _, mode := range []string{"normal", "force after command", "force before command", "restart failure", "invalid config"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("CODEX_HOME", dir)
			bin := filepath.Join(dir, "codex")
			script := `#!/bin/sh
case "$*" in
  'debug models --bundled') printf '%s' '{"models":[{"slug":"builtin"}]}' ;;
  'app-server daemon restart')
    test -f "$CODEX_HOME/codex-bridge-models.json" || exit 1
    printf restarted > "$CODEX_HOME/restart-called"
    exit "${RESTART_EXIT:-0}" ;;
  *) exit 1 ;;
esac
`
			if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir)
			t.Setenv("RESTART_EXIT", "0")
			path := filepath.Join(dir, "bridge.yaml")
			config := "models:\n  - name: custom\n    base_url: http://127.0.0.1:1/v1\n    api: chat\n"
			if mode == "invalid config" {
				config = "invalid: true\n"
			}
			if err := os.WriteFile(path, []byte(config), 0600); err != nil {
				t.Fatal(err)
			}
			args := []string{"--config", path, "sync"}
			if mode == "force before command" {
				args = []string{"--force", "sync", "--config", path}
			} else if mode != "normal" {
				args = append(args, "--force")
			}
			if mode == "restart failure" {
				t.Setenv("RESTART_EXIT", "42")
			}
			err := run(args)
			if mode == "restart failure" {
				if err == nil || !strings.Contains(err.Error(), "config synced on disk, but Codex server restart failed") {
					t.Fatal("restart failure not reported accurately:", err)
				}
			} else if (err != nil) != (mode == "invalid config") {
				t.Fatal("unexpected sync result:", err)
			}
			_, statErr := os.Stat(filepath.Join(dir, "restart-called"))
			wantRestart := mode != "normal" && mode != "invalid config"
			if (statErr == nil) != wantRestart {
				t.Fatal("incorrect daemon restart behavior:", statErr)
			}
			if mode != "invalid config" {
				c, err := loadConfig(path)
				if err != nil || diskSyncReason(t, path, c) != "" {
					t.Fatal("sync did not leave valid settings on disk:", err)
				}
			}
		})
	}
	if err := run([]string{"init", "--force"}); err == nil || !strings.Contains(err.Error(), "only supported with sync") {
		t.Fatal("--force allowed outside sync:", err)
	}
}

func TestSyncIdempotentAndUnsyncPreservesUserEdits(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", dir)
	bin := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf '%s' '{\"models\":[{\"slug\":\"builtin\",\"model_messages\":{\"instructions_template\":\"instructions\"}}]}'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(bin)+":"+os.Getenv("PATH"))
	target := filepath.Join(dir, "config.toml")
	original := "# keep this comment\nmodel_provider = 'prior'\nmodel = 'builtin'\n[model_providers.prior]\nname = 'Prior'\nbase_url = 'https://example.com/v1'\n"
	if err := os.WriteFile(target, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "bridge.yaml")
	c := Config{Listen: "127.0.0.1:8787", Models: []Model{{Name: "custom", Model: "remote", API: "chat", ContextWindow: 32768}}}
	if diskSyncReason(t, configPath, c) == "" {
		t.Fatal("reported synced before sync")
	}
	if err := syncCodex(configPath, c, false); err != nil {
		t.Fatal(err)
	}
	first, _ := os.ReadFile(target)
	if err := syncCodex(configPath, c, false); err != nil {
		t.Fatal(err)
	}
	second, _ := os.ReadFile(target)
	if !bytes.Equal(first, second) {
		t.Fatal("sync changes config on every invocation")
	}
	if reason := diskSyncReason(t, configPath, c); reason != "" {
		t.Fatal("reported unsynced after sync:", reason)
	}
	changed := c
	changed.Listen = "127.0.0.1:9999"
	if diskSyncReason(t, configPath, changed) == "" {
		t.Fatal("missed changed listen address")
	}
	changed = c
	changed.Models = append([]Model(nil), c.Models...)
	changed.Models[0].Vision = true
	if diskSyncReason(t, configPath, changed) == "" {
		t.Fatal("missed changed model metadata")
	}
	changed.Models = nil
	if diskSyncReason(t, configPath, changed) == "" {
		t.Fatal("missed removed model")
	}
	changed = c
	changed.Models = append([]Model(nil), c.Models...)
	changed.Models[0].APIKey = "new-key"
	changed.Models[0].UnknownEndpoints = "native"
	changed.Models[0].Params = object{"temperature": 0.5}
	if reason := diskSyncReason(t, configPath, changed); reason != "" {
		t.Fatal("hot-loaded settings should not require sync:", reason)
	}
	catalogPath := filepath.Join(dir, "codex-bridge-models.json")
	catalog, _ := os.ReadFile(catalogPath)
	if err := os.WriteFile(catalogPath, []byte(`{"models":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if diskSyncReason(t, configPath, c) == "" {
		t.Fatal("missed edited catalog")
	}
	if err := os.WriteFile(catalogPath, catalog, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, append(second, []byte("\n[projects.\"/new\"]\ntrust_level = 'trusted'\n")...), 0600); err != nil {
		t.Fatal(err)
	}
	if reason := diskSyncReason(t, configPath, c); reason != "" {
		t.Fatal("unrelated Codex settings should not affect sync:", reason)
	}
	if err := unsyncCodex(); err != nil {
		t.Fatal(err)
	}
	if diskSyncReason(t, configPath, c) == "" {
		t.Fatal("reported synced after unsync")
	}
	result, _ := os.ReadFile(target)
	var parsed object
	if err := toml.Unmarshal(result, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["model_provider"] != "prior" || obj(obj(parsed["projects"])["/new"])["trust_level"] != "trusted" || !bytes.Contains(result, []byte("# keep this comment")) {
		t.Fatal(string(result))
	}
}

func TestExternalModelsSortBeforeBuiltins(t *testing.T) {
	base := object{"models": []any{object{"slug": "builtin", "priority": -10}}}
	c := Config{Models: []Model{{Name: "first"}, {Name: "second"}}}
	catalog, err := makeCatalog(base, c)
	if err != nil {
		t.Fatal(err)
	}
	models := arr(catalog["models"])
	if number(obj(models[1])["priority"]) >= number(obj(models[2])["priority"]) || number(obj(models[2])["priority"]) >= number(obj(models[0])["priority"]) {
		t.Fatal("external models are not first in config order")
	}
}

func TestNativeModelCache(t *testing.T) {
	const original = `{"models":[{"slug":"builtin"}]}`
	const updated = `{"models":[{"slug":"builtin"},{"slug":"gpt-6.1-terra"}]}`
	for _, endpoint := range []string{"/v1/responses", "/v1/responses/compact"} {
		t.Run(endpoint, func(t *testing.T) {
			catalogCalls := mockBundledCatalog(t, original)
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte("models: []\n"), 0600); err != nil {
				t.Fatal(err)
			}
			b := newBridge(path, "local-secret")
			calls, status := 0, 200
			b.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.String() != "https://chatgpt.com/backend-api/codex"+strings.TrimPrefix(endpoint, "/v1") || r.Header.Get("Authorization") != "Bearer subscription-secret" {
					t.Fatal("incorrect native route")
				}
				if status == 0 {
					return nil, fmt.Errorf("connection failed")
				}
				return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("upstream response"))}, nil
			})
			reads := 0
			for _, tc := range []struct {
				name, model, catalog           string
				upstream, want, newReads, sent int
			}{
				{"initial load", "builtin", original, 200, 200, 1, 1},
				{"cache hit", "builtin", `{`, 200, 200, 0, 1},
				{"new model", "gpt-6.1-terra", updated, 200, 200, 1, 1},
				{"new model cached", "gpt-6.1-terra", `{`, 200, 200, 0, 1},
				{"model error", "gpt-6.1-terra", original, 404, 404, 0, 1},
				{"removed model after error", "gpt-6.1-terra", original, 200, 400, 1, 0},
				{"broken catalog", "gpt-6.1-terra", `{`, 200, 503, 1, 0},
				{"empty catalog", "gpt-6.1-terra", `{"models":[]}`, 200, 503, 1, 0},
				{"recovery", "gpt-6.1-terra", updated, 200, 200, 1, 1},
				{"connection error", "gpt-6.1-terra", updated, 0, 502, 0, 1},
				{"reload after connection error", "gpt-6.1-terra", updated, 200, 200, 1, 1},
				{"server error", "gpt-6.1-terra", updated, 500, 500, 0, 1},
				{"reload after server error", "gpt-6.1-terra", updated, 200, 200, 1, 1},
			} {
				t.Run(tc.name, func(t *testing.T) {
					t.Setenv("TEST_CODEX_CATALOG", tc.catalog)
					status = tc.upstream
					before := calls
					r := httptest.NewRequest("POST", endpoint, strings.NewReader(`{"model":"`+tc.model+`","input":[]}`))
					r.Header.Set("X-Codex-Bridge-Token", "local-secret")
					r.Header.Set("Authorization", "Bearer subscription-secret")
					r.Header.Set("ChatGPT-Account-ID", "account")
					w := httptest.NewRecorder()
					b.ServeHTTP(w, r)
					if w.Code != tc.want || calls-before != tc.sent {
						t.Fatal(w.Code, w.Body.String(), "upstream calls:", calls-before)
					}
					if tc.sent == 1 && status != 0 && w.Body.String() != "upstream response" {
						t.Fatal("changed upstream response:", w.Body.String())
					}
					reads += tc.newReads
					log, err := os.ReadFile(catalogCalls)
					if err != nil || len(log) != reads {
						t.Fatalf("catalog reads=%d, want=%d: %v", len(log), reads, err)
					}
				})
			}
		})
	}
}

func TestNativeModelCacheConcurrent(t *testing.T) {
	mockBundledCatalog(t, `{"models":[{"slug":"builtin"}]}`)
	b := newBridge("", "")
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 4; j++ {
				known, err := b.isBuiltin("builtin")
				if err != nil || !known {
					t.Errorf("concurrent lookup failed: %v", err)
				}
				b.invalidateModels()
			}
		}()
	}
	wg.Wait()
}

func TestStopWaitsForRequests(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(upstream.Close)
	t.Cleanup(unblock)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := Config{Listen: listener.Addr().String(), Models: []Model{{Name: "custom", API: "responses", BaseURL: upstream.URL}}}
	_ = listener.Close()
	path := filepath.Join(t.TempDir(), "config.yaml")
	data, err := yaml.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- serve(path, c, "local") }()
	t.Cleanup(func() {
		unblock()
		_ = control(c, "local", path, "POST", "/stop")
		select {
		case err := <-served:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Error("server did not stop")
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for control(c, "local", path, "GET", "/health") != nil {
		if time.Now().After(deadline) {
			t.Fatal("server did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	requestDone := make(chan error, 1)
	go func() {
		r, _ := http.NewRequest("POST", "http://"+c.Listen+"/v1/responses", strings.NewReader(`{"model":"custom","input":[]}`))
		r.Header.Set("X-Codex-Bridge-Token", "local")
		client := &http.Client{Timeout: 5 * time.Second}
		resp, err := client.Do(r)
		if err == nil {
			defer resp.Body.Close()
			body, readErr := io.ReadAll(resp.Body)
			if readErr != nil || resp.StatusCode != 200 || string(body) != "ok" {
				err = fmt.Errorf("request interrupted: status=%d body=%q error=%v", resp.StatusCode, body, readErr)
			}
		}
		requestDone <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("request did not reach upstream")
	}
	stopped := make(chan error, 1)
	go func() { stopped <- stop(path, c, "local") }()
	select {
	case err := <-stopped:
		t.Fatal("stop returned before request finished:", err)
	case <-time.After(250 * time.Millisecond):
	}
	unblock()
	if err := <-requestDone; err != nil {
		t.Fatal(err)
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".running"); !os.IsNotExist(err) {
		t.Fatal("shutdown left the old running marker:", err)
	}
}

func TestResponsesPassthroughAndAuthErrors(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // External requests do not need the Codex catalog.
	p := filepath.Join(t.TempDir(), "config.toml")
	config := []byte("[[models]]\nname='native'\nmodel='remote'\napi='responses'\nbase_url='https://provider.example/v1'\napi_key_env='BRIDGE_TEST_KEY'\n[models.params]\ntemperature=0.7\n")
	if err := os.WriteFile(p, config, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BRIDGE_TEST_KEY", "test-secret")
	b := newBridge(p, "local")
	for _, status := range []int{200, 401, 302} {
		b.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			body := decode(t, string(raw))
			if r.URL.Path != "/v1/responses" || body["model"] != "remote" || body["input"] != "question" || body["temperature"] != 0.7 || r.Header.Get("Authorization") != "Bearer test-secret" {
				t.Fatal(r.URL, body)
			}
			return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: test-secret\n\n"))}, nil
		})
		r := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"native","input":"question","stream":true}`))
		r.Header.Set("X-Codex-Bridge-Token", "local")
		w := httptest.NewRecorder()
		b.ServeHTTP(w, r)
		if status == 200 {
			if w.Body.String() != "data: test-secret\n\n" {
				t.Fatal(w.Body.String())
			}
		} else if w.Code != 502 || strings.Contains(w.Body.String(), "test-secret") {
			t.Fatal(w.Code, w.Body.String())
		}
	}
}

func TestSwitchToResponsesKeepsReasoningWithoutDanglingIDs(t *testing.T) {
	req := decode(t, `{"input":[{"type":"reasoning","id":"rs_bridge_123","summary":[{"type":"summary_text","text":"Useful thought"}]},{"type":"message","id":"msg_bridge_456","role":"assistant","content":[{"type":"output_text","text":"Answer"}]},{"type":"reasoning","id":"rs_openai","encrypted_content":"opaque","summary":[]},{"type":"function_call","id":"fc_bridge_789","call_id":"call_123","name":"read","arguments":"{}"}]}`)
	normalizeResponsesInput(req)
	input := arr(req["input"])
	if obj(input[0])["type"] != "message" || !strings.Contains(str(obj(arr(obj(input[0])["content"])[0])["text"]), "Useful thought") {
		t.Fatal(input)
	}
	if obj(input[1])["id"] != nil || obj(input[2])["encrypted_content"] != "opaque" || obj(input[3])["id"] != nil || obj(input[3])["call_id"] != "call_123" {
		t.Fatal(input)
	}
}

func TestProviderURLs(t *testing.T) {
	for _, tc := range []struct{ base, suffix, want string }{
		{"https://example.com/api/v1?api-version=1", "/chat/completions", "https://example.com/api/v1/chat/completions?api-version=1"},
		{"https://example.com/v1/chat/completions", "/chat/completions", "https://example.com/v1/chat/completions"},
		{"https://example.com/v1/responses?version=2", "/responses/compact", "https://example.com/v1/responses/compact?version=2"},
	} {
		if got := endpointURL(tc.base, tc.suffix); got != tc.want {
			t.Fatalf("got %s, want %s", got, tc.want)
		}
	}
}

func TestAttachmentsInToolResultsAndInlineFiles(t *testing.T) {
	req := decode(t, `{"input":[{"role":"user","content":[{"type":"input_file","filename":"report.pdf","file_data":"data:application/pdf;base64,JVBERi0="}]},{"type":"function_call","call_id":"c1","name":"view_image","arguments":"{}"},{"type":"function_call","call_id":"c2","name":"read","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":[{"type":"input_text","text":"Image"},{"type":"input_image","image_url":"data:image/png;base64,AA"}]},{"type":"function_call_output","call_id":"c2","output":"text"}]}`)
	chat, _, err := toChat(req)
	if err != nil {
		t.Fatal(err)
	}
	messages := arr(chat["messages"])
	file := obj(obj(arr(obj(messages[0])["content"])[0])["file"])
	if file["filename"] != "report.pdf" || file["file_data"] != "data:application/pdf;base64,JVBERi0=" {
		t.Fatal(file)
	}
	if len(messages) != 5 || obj(messages[2])["role"] != "tool" || obj(messages[3])["role"] != "tool" || obj(messages[4])["role"] != "user" {
		t.Fatal(messages)
	}
	for _, p := range arr(obj(messages[2])["content"]) {
		if obj(p)["type"] != "text" {
			t.Fatal("media leaked into Chat tool message")
		}
	}
	media := arr(obj(messages[4])["content"])
	if obj(obj(media[1])["image_url"])["url"] != "data:image/png;base64,AA" {
		t.Fatal(media)
	}
}

func TestCacheControlsAndPromptPrefixStayStable(t *testing.T) {
	req := decode(t, `{"model":"alias","instructions":"unchanging instructions","prompt_cache_key":"same-thread","prompt_cache_retention":"24h","prompt_cache_options":{"mode":"explicit","ttl":"30m"},"tools":[{"type":"function","name":"read","parameters":{"type":"object"}}],"input":[{"role":"user","content":[{"type":"input_text","text":"stable context","prompt_cache_breakpoint":{"mode":"explicit"},"cache_control":{"type":"ephemeral"}}]}]}`)
	first, _, err := toChat(req)
	if err != nil {
		t.Fatal(err)
	}
	firstJSON, _ := json.Marshal(first)
	for _, key := range []string{"prompt_cache_key", "prompt_cache_retention", "prompt_cache_options"} {
		want, _ := json.Marshal(req[key])
		got, _ := json.Marshal(first[key])
		if !bytes.Equal(want, got) {
			t.Fatalf("lost %s", key)
		}
	}
	for i := 0; i < 20; i++ {
		repeated, _, err := toChat(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(repeated)
		if !bytes.Equal(firstJSON, b) {
			t.Fatal("identical input changed its upstream representation")
		}
	}
	req["input"] = append(arr(req["input"]), object{"type": "message", "id": "msg_bridge_random", "role": "assistant", "content": []any{object{"type": "output_text", "text": "ACK"}}}, object{"role": "user", "content": "next turn"})
	next, _, err := toChat(req)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"tools", "prompt_cache_key", "prompt_cache_retention", "prompt_cache_options"} {
		a, _ := json.Marshal(first[key])
		b, _ := json.Marshal(next[key])
		if !bytes.Equal(a, b) {
			t.Fatalf("%s changed", key)
		}
	}
	prefix, _ := json.Marshal(arr(next["messages"])[:len(arr(first["messages"]))])
	old, _ := json.Marshal(first["messages"])
	if !bytes.Equal(prefix, old) {
		t.Fatal("new turn mutated the cached prefix")
	}
	part := obj(arr(obj(arr(first["messages"])[1])["content"])[0])
	if part["prompt_cache_breakpoint"] == nil || part["cache_control"] == nil {
		t.Fatal("lost content cache controls")
	}
}

func TestCacheUsageAccounting(t *testing.T) {
	for _, tc := range []struct {
		usage  string
		cached float64
	}{
		{`{"prompt_tokens":1000,"completion_tokens":20,"total_tokens":1020,"prompt_tokens_details":{"cached_tokens":800}}`, 800},
		{`{"prompt_tokens":1000,"completion_tokens":20,"total_tokens":1020,"prompt_cache_hit_tokens":700,"prompt_cache_miss_tokens":300}`, 700},
		{`{"prompt_tokens":1000,"completion_tokens":20,"total_tokens":1020,"prompt_tokens_details":{"cached_tokens":0},"prompt_cache_hit_tokens":700}`, 0},
	} {
		got := responsesUsage(decode(t, tc.usage))
		if number(got["input_tokens"]) != 1000 || number(obj(got["input_tokens_details"])["cached_tokens"]) != tc.cached {
			t.Fatal(got)
		}
	}
}

func TestCatalogAddsSubscriptionModels(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", dir)
	script := "#!/bin/sh\ncase \"$*\" in\n  'debug models --bundled') printf '%s' '{\"models\":[{\"slug\":\"builtin\"}]}' ;;\n  --version) echo codex-cli 1.2.3 ;;\n  *) exit 1 ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(`{"tokens":{"access_token":"secret","account_id":"account"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("client_version") != "1.2.3" || r.Header.Get("Authorization") != "Bearer secret" || r.Header.Get("ChatGPT-Account-ID") != "account" {
			w.WriteHeader(401)
			return
		}
		fmt.Fprint(w, `{"models":[{"slug":"new"},{"slug":"builtin","remote":true}]}`)
	}))
	defer server.Close()
	old := subscriptionModelsURL
	subscriptionModelsURL = server.URL
	defer func() { subscriptionModelsURL = old }()
	catalog, err := codexCatalog()
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := json.Marshal(catalog); string(got) != `{"models":[{"slug":"builtin"},{"slug":"new"}]}` {
		t.Fatal(string(got))
	}
}
