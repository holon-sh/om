// Command bench measures how long a tool call takes through an MCP server of an OpenAPI document: it starts the server
// on a copy of the document whose API is a local HTTPS stub, calls one tool from one caller and then from many, and
// prints the server's name, the median milliseconds of a call from one caller, the calls per second from many, the
// calls per second of CPU time the server spent on them, the most megabytes of memory the server held at once, and how
// many calls failed. bench/run.sh runs it for om and for other servers.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

var (
	name    = flag.String("name", "", "the server's name in the output")
	command = flag.String("cmd", "", "the shell command that starts the server; it reads the document at $BENCH_SPEC, calls the API at $BENCH_API and trusts the certificate at $SSL_CERT_FILE")
	address = flag.String("url", "stdio", "the server's Streamable HTTP endpoint, or stdio")
	current = flag.Bool("current", false, "speak MCP 2026-07-28, not 2025-06-18")
	spec    = flag.String("spec", "", "the OpenAPI document, as JSON")
	tool    = flag.String("tool", "", "the operationId to call; servers rename it, so its letters and digits are matched")
	args    = flag.String("args", "{}", "the call's arguments")
	body    = flag.String("body", "{}", "the JSON the API answers every request with")
	callers = flag.Int("callers", 64, "concurrent callers")
	length  = flag.Duration("for", 5*time.Second, "how long the concurrent callers call")
	output  = flag.String("log", os.DevNull, "where the server's own output goes")
)

func main() {
	flag.Parse()
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "bench:", err)
		os.Exit(1)
	}
}

func run() error {
	api := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, *body)
	}))
	api.EnableHTTP2 = true
	api.Config.ErrorLog = log.New(io.Discard, "", 0)
	api.StartTLS()
	defer api.Close()
	directory, err := os.MkdirTemp("", "bench")
	if err != nil {
		return err
	}
	defer os.RemoveAll(directory)
	certificate := filepath.Join(directory, "api.pem")
	if err := os.WriteFile(certificate, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: api.Certificate().Raw}), 0o600); err != nil {
		return err
	}
	document, err := os.ReadFile(*spec)
	if err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(document, &fields); err != nil {
		return err
	}
	fields["servers"], _ = json.Marshal([]map[string]string{{"url": api.URL}})
	document, _ = json.Marshal(fields)
	served := filepath.Join(directory, "openapi.json")
	if err := os.WriteFile(served, document, 0o600); err != nil {
		return err
	}

	server := exec.Command("sh", "-c", *command)
	server.Env = append(os.Environ(), "BENCH_SPEC="+served, "BENCH_API="+api.URL,
		"SSL_CERT_FILE="+certificate, "NODE_EXTRA_CA_CERTS="+certificate, "REQUESTS_CA_BUNDLE="+certificate)
	logged, err := os.Create(*output)
	if err != nil {
		return err
	}
	server.Stdout, server.Stderr = logged, logged
	server.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c := &client{}
	if *address == "stdio" {
		server.Stdout = nil
		c.stdin, _ = server.StdinPipe()
		stdout, _ := server.StdoutPipe()
		go c.read(stdout)
	}
	if err := server.Start(); err != nil {
		return err
	}
	defer syscall.Kill(-server.Process.Pid, syscall.SIGKILL)
	exited := make(chan struct{})
	go func() { server.Wait(); close(exited) }()

	listed, err := c.list(exited)
	if err != nil {
		return err
	}
	call := map[string]any{"arguments": json.RawMessage(*args)}
	for _, candidate := range listed {
		if strings.HasSuffix(letters(candidate), letters(*tool)) {
			call["name"] = candidate
		}
	}
	if call["name"] == nil {
		return fmt.Errorf("%s lists no tool for %s", *name, *tool)
	}
	if err := c.call(call); err != nil {
		return err
	}

	var alone []time.Duration
	for range 300 {
		start := time.Now()
		if err := c.call(call); err != nil {
			return err
		}
		alone = append(alone, time.Since(start))
	}
	slices.Sort(alone)

	before, err := cpu(server.Process.Pid)
	if err != nil {
		return err
	}
	var done, failed atomic.Int64
	deadline := time.Now().Add(*length)
	var group sync.WaitGroup
	for range *callers {
		group.Go(func() {
			for time.Now().Before(deadline) {
				if c.call(call) != nil {
					failed.Add(1)
				} else {
					done.Add(1)
				}
			}
		})
	}
	group.Wait()
	after, err := cpu(server.Process.Pid)
	if err != nil {
		return err
	}
	syscall.Kill(-server.Process.Pid, syscall.SIGKILL)
	<-exited
	held := server.ProcessState.SysUsage().(*syscall.Rusage).Maxrss
	if runtime.GOOS == "linux" {
		held <<= 10
	}
	fmt.Printf("%s\t%.3f\t%.0f\t%.0f\t%.0f\t%d\n", *name, float64(alone[len(alone)/2].Microseconds())/1000, float64(done.Load())/length.Seconds(),
		float64(done.Load())/(after-before).Seconds(), float64(held)/(1<<20), failed.Load())
	return nil
}

func cpu(group int) (time.Duration, error) {
	listed, err := exec.Command("ps", "-A", "-o", "pgid=,time=").Output()
	if err != nil {
		return 0, err
	}
	var spent time.Duration
	for line := range strings.Lines(string(listed)) {
		fields := strings.Fields(line)
		if len(fields) != 2 || fields[0] != strconv.Itoa(group) {
			continue
		}
		var seconds float64
		for part := range strings.SplitSeq(fields[1], ":") {
			value, _ := strconv.ParseFloat(part, 64)
			seconds = seconds*60 + value
		}
		spent += time.Duration(seconds * float64(time.Second))
	}
	return spent, nil
}

func letters(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, strings.ToLower(s))
}

// client speaks MCP to the server over Streamable HTTP, or over stdio when stdin is set.
type client struct {
	stdin   io.Writer
	writing sync.Mutex
	waiting sync.Map // the channel each request's response arrives on, by the request's id
	session string
	ids     atomic.Int64
}

var streamable = &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 256}, Timeout: 2 * time.Minute}

// list is the names of the server's tools, once it answers.
func (c *client) list(exited <-chan struct{}) ([]string, error) {
	for {
		err := c.greet()
		if err == nil {
			break
		}
		select {
		case <-exited:
			return nil, fmt.Errorf("the server exited: %w", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	var names []string
	for params := map[string]any{}; ; {
		result, err := c.request("tools/list", params)
		if err != nil {
			return nil, err
		}
		var page struct {
			Tools      []struct{ Name string }
			NextCursor string
		}
		json.Unmarshal(result, &page)
		for _, tool := range page.Tools {
			names = append(names, tool.Name)
		}
		if page.NextCursor == "" {
			return names, nil
		}
		params = map[string]any{"cursor": page.NextCursor}
	}
}

// greet is the first exchange a server answers: MCP 2026-07-28 has none of its own.
func (c *client) greet() error {
	if *current {
		_, err := c.request("tools/list", map[string]any{})
		return err
	}
	_, err := c.request("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
		"clientInfo": map[string]string{"name": "bench", "version": "1"}})
	if err == nil {
		c.post(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	}
	return err
}

// call fails for a tool error as for a protocol error: a refused call is not a call the server made.
func (c *client) call(params map[string]any) error {
	raw, err := c.request("tools/call", params)
	var result struct{ IsError bool }
	if json.Unmarshal(raw, &result); err == nil && result.IsError {
		err = fmt.Errorf("tool error: %.200s", raw)
	}
	return err
}

func (c *client) request(method string, params map[string]any) (json.RawMessage, error) {
	id := strconv.FormatInt(c.ids.Add(1), 10)
	if *current {
		params = maps.Clone(params)
		params["_meta"] = map[string]any{
			"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
			"io.modelcontextprotocol/clientInfo":         map[string]string{"name": "bench", "version": "1"},
			"io.modelcontextprotocol/clientCapabilities": map[string]any{},
		}
	}
	arrived := make(chan []byte, 1)
	c.waiting.Store(id, arrived)
	defer c.waiting.Delete(id)
	if err := c.post(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(id), "method": method, "params": params}); err != nil {
		return nil, err
	}
	var response struct {
		Result json.RawMessage
		Error  json.RawMessage
	}
	select {
	case raw := <-arrived:
		if err := json.Unmarshal(raw, &response); err != nil {
			return nil, err
		}
	case <-time.After(2 * time.Minute):
		return nil, errors.New("no response to " + method)
	}
	if response.Error != nil {
		return nil, fmt.Errorf("%s: %s", method, response.Error)
	}
	return response.Result, nil
}

// post sends message, and over HTTP delivers what the server answers on the same exchange.
func (c *client) post(message map[string]any) error {
	encoded, _ := json.Marshal(message)
	if c.stdin != nil {
		c.writing.Lock()
		defer c.writing.Unlock()
		_, err := c.stdin.Write(append(encoded, '\n'))
		return err
	}
	request, _ := http.NewRequest("POST", *address, bytes.NewReader(encoded))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("Mcp-Protocol-Version", "2025-06-18")
	if *current {
		request.Header.Set("Mcp-Protocol-Version", "2026-07-28")
		request.Header.Set("Mcp-Method", message["method"].(string))
		if name, ok := message["params"].(map[string]any)["name"].(string); ok {
			request.Header.Set("Mcp-Name", name)
		}
	}
	if c.session != "" {
		request.Header.Set("Mcp-Session-Id", c.session)
	}
	answer, err := streamable.Do(request)
	if err != nil {
		return err
	}
	defer answer.Body.Close()
	if c.session == "" {
		c.session = answer.Header.Get("Mcp-Session-Id")
	}
	if answer.StatusCode >= 300 {
		text, _ := io.ReadAll(answer.Body)
		return fmt.Errorf("HTTP %d: %.200s", answer.StatusCode, text)
	}
	c.read(answer.Body)
	return nil
}

// read delivers each response among the server's messages, one a line or one an event, to the request that waits for
// it.
func (c *client) read(messages io.Reader) {
	lines := bufio.NewScanner(messages)
	lines.Buffer(nil, 1<<30)
	for lines.Scan() {
		line := bytes.TrimPrefix(lines.Bytes(), []byte("data:"))
		var message struct{ ID json.RawMessage }
		if json.Unmarshal(line, &message) == nil {
			if arrived, found := c.waiting.Load(string(message.ID)); found {
				arrived.(chan []byte) <- bytes.Clone(line)
			}
		}
	}
}
