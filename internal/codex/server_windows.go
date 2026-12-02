package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

type Client struct{}

type message struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

type server struct {
	cmd      *exec.Cmd
	input    io.WriteCloser
	lines    *bufio.Scanner
	sequence int
	deferred []message
}

func connect(ctx context.Context, profile string) (*server, error) {
	args := []string{"app-server", "--listen", "stdio://"}
	if profile != "" && profile != "default" {
		args = append([]string{"--profile", profile}, args...)
	}
	cmd := exec.CommandContext(ctx, "codex.exe", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	cmd.WaitDelay = 3 * time.Second
	input, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		input.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		input.Close()
		output.Close()
		return nil, errors.New("could not start Codex App Server")
	}
	s := &server{cmd: cmd, input: input, lines: bufio.NewScanner(output)}
	s.lines.Buffer(make([]byte, 16384), 4*1024*1024)
	if err := s.call("initialize", map[string]any{"clientInfo": map[string]string{"name": "ariadflow", "version": "1"}}, nil); err != nil {
		s.close()
		return nil, err
	}
	if err := s.send(map[string]string{"method": "initialized"}); err != nil {
		s.close()
		return nil, err
	}
	return s, nil
}

func (s *server) close() {
	_ = s.input.Close()
	_ = s.cmd.Process.Kill()
	_ = s.cmd.Wait()
}

func (s *server) send(body any) error {
	if err := json.NewEncoder(s.input).Encode(body); err != nil {
		return errors.New("Codex App Server input was closed")
	}
	return nil
}

func (s *server) read() (message, error) {
	for s.lines.Scan() {
		var m message
		if json.Unmarshal(s.lines.Bytes(), &m) != nil {
			return m, errors.New("invalid Codex App Server message")
		}
		if len(m.ID) > 0 && m.Method != "" {
			if err := s.send(map[string]any{"id": m.ID, "error": map[string]any{"code": -32601, "message": "Interactive requests are unavailable"}}); err != nil {
				return m, err
			}
			continue
		}
		return m, nil
	}
	return message{}, errors.New("Codex App Server ended before sending the result")
}

func (s *server) call(method string, params, out any) error {
	s.sequence++
	request := map[string]any{"method": method, "id": s.sequence}
	if params != nil {
		request["params"] = params
	}
	if err := s.send(request); err != nil {
		return err
	}
	for {
		m, err := s.read()
		if err != nil {
			return err
		}
		var id int
		if json.Unmarshal(m.ID, &id) != nil || id != s.sequence {
			if m.Method == "turn/completed" || m.Method == "item/completed" {
				s.deferred = append(s.deferred, m)
			}
			continue
		}
		if len(m.Error) > 0 && string(m.Error) != "null" {
			return errors.New("Codex App Server " + method + " failed")
		}
		if out == nil {
			return nil
		}
		if json.Unmarshal(m.Result, out) != nil {
			return errors.New("invalid response to Codex App Server " + method)
		}
		return nil
	}
}

func (s *server) usage() (Usage, error) {
	var reply struct{ Account *struct{ Type, Email string } }
	if err := s.call("account/read", map[string]bool{"refreshToken": false}, &reply); err != nil {
		return Usage{}, err
	}
	if reply.Account == nil || (reply.Account.Type != "chatgpt" && reply.Account.Type != "chatgptAuthTokens") {
		return Usage{}, errors.New("Codex profile has no readable ChatGPT account")
	}
	var limits rateResponse
	if err := s.call("account/rateLimits/read", nil, &limits); err != nil {
		return Usage{}, err
	}
	result := limits.usage(accountKey(reply.Account.Type, reply.Account.Email))
	if len(result.Buckets) == 0 {
		return Usage{}, errors.New("Codex returned no identifiable quota buckets")
	}
	return result, nil
}

func (Client) Read(ctx context.Context, profile string) (Usage, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	s, err := connect(ctx, profile)
	if err != nil {
		return Usage{}, err
	}
	defer s.close()
	return s.usage()
}

type Decision struct {
	OK      *bool   `json:"ok"`
	Message *string `json:"message"`
}

type TurnResult struct {
	Decision *Decision `json:"decision,omitempty"`
	Limit    *Limit    `json:"limit,omitempty"`
	Failure  string    `json:"failure,omitempty"`
}

func (Client) Turn(ctx context.Context, profile, cwd, sandbox, prompt string, schema json.RawMessage) (TurnResult, error) {
	s, err := connect(ctx, profile)
	if err != nil {
		return TurnResult{}, err
	}
	defer s.close()
	var thread struct {
		Thread        struct{ ID string }
		ModelProvider string
	}
	if err := s.call("thread/start", map[string]any{"cwd": cwd, "ephemeral": true, "approvalPolicy": "never", "sandbox": sandbox}, &thread); err != nil {
		return TurnResult{}, err
	}
	if thread.Thread.ID == "" {
		return TurnResult{}, errors.New("Codex did not identify the new thread")
	}
	var started struct{ Turn struct{ ID string } }
	if err := s.call("turn/start", map[string]any{"threadId": thread.Thread.ID, "outputSchema": schema,
		"input": []map[string]string{{"type": "text", "text": prompt}}}, &started); err != nil {
		return TurnResult{}, err
	}
	if started.Turn.ID == "" {
		return TurnResult{}, errors.New("Codex did not identify the new turn")
	}
	return s.finishTurn(thread.Thread.ID, started.Turn.ID, thread.ModelProvider == "openai")
}

func (s *server) finishTurn(thread, turn string, openAIProvider bool) (TurnResult, error) {
	var answer string
	for {
		var m message
		if len(s.deferred) > 0 {
			m = s.deferred[0]
			s.deferred = s.deferred[1:]
		} else {
			var err error
			m, err = s.read()
			if err != nil {
				return TurnResult{}, err
			}
		}
		switch m.Method {
		case "item/completed":
			var p struct {
				ThreadID, TurnID string
				Item             struct{ Type, Text string }
			}
			if json.Unmarshal(m.Params, &p) == nil && p.ThreadID == thread && p.TurnID == turn && p.Item.Type == "agentMessage" {
				answer = p.Item.Text
			}
		case "turn/completed":
			var p struct {
				ThreadID string
				Turn     struct {
					ID, Status string
					Error      *struct{ CodexErrorInfo json.RawMessage }
				}
			}
			if json.Unmarshal(m.Params, &p) != nil || p.ThreadID != thread || p.Turn.ID != turn {
				continue
			}
			if p.Turn.Status == "completed" {
				var result Decision
				if json.Unmarshal([]byte(answer), &result) != nil || result.OK == nil || result.Message == nil {
					return TurnResult{}, errors.New("Codex did not return the requested decision")
				}
				return TurnResult{Decision: &result}, nil
			}
			if openAIProvider && p.Turn.Status == "failed" && p.Turn.Error != nil && string(p.Turn.Error.CodexErrorInfo) == `"usageLimitExceeded"` {
				if usage, err := s.usage(); err == nil {
					if limit := DetectLimit(usage, time.Now()); limit != nil {
						return TurnResult{Limit: limit}, nil
					}
				}
				return TurnResult{Failure: "Codex usage limit requires operator review; no resettable bucket was identified"}, nil
			}
			return TurnResult{Failure: "Codex turn failed without a confirmed resettable usage limit"}, nil
		}
	}
}
