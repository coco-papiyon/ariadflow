package codex

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

type writes struct{ bytes.Buffer }

func (*writes) Close() error { return nil }

func TestTerminalTurnAndMatchingRateLimit(t *testing.T) {
	const start = `{"method":"error","params":{"threadId":"thread","turnId":"turn","error":{"codexErrorInfo":"usageLimitExceeded"}}}
{"method":"turn/completed","params":{"threadId":"other","turn":{"id":"turn","status":"failed","error":{"codexErrorInfo":"usageLimitExceeded"}}}}
`
	terminal := func(status, kind string) string {
		return fmt.Sprintf(`{"method":"turn/completed","params":{"threadId":"thread","turn":{"id":"turn","status":%q,"error":{"codexErrorInfo":%q}}}}`+"\n", status, kind)
	}
	usage := fmt.Sprintf(`{"id":1,"result":{"account":{"type":"chatgpt","email":"example@example.invalid"}}}
{"id":2,"result":{"rateLimitsByLimitId":{"codex":{"limitId":"codex","rateLimitReachedType":"rate_limit_reached","primary":{"usedPercent":100,"windowDurationMins":300,"resetsAt":%d}}}}}`+"\n", time.Now().Add(time.Minute).Unix())
	for _, test := range []struct {
		name, events      string
		limited, decision bool
		otherProvider     bool
	}{
		{"confirmed", start + terminal("failed", "usageLimitExceeded") + usage, true, false, false},
		{"generic", start + terminal("failed", "httpConnectionFailed"), false, false, false},
		{"no matching ChatGPT bucket", start + terminal("failed", "usageLimitExceeded") + strings.Replace(usage, "rate_limit_reached", "credits_exhausted", 1), false, false, false},
		{"success despite early or unrelated error", start + `{"method":"item/completed","params":{"threadId":"thread","turnId":"turn","item":{"type":"agentMessage","text":"{\"ok\":true,\"message\":\"verified\"}"}}}` + "\n" + terminal("completed", ""), false, true, false},
		{"other provider", start + terminal("failed", "usageLimitExceeded") + usage, false, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var sent writes
			s := server{input: &sent, lines: bufio.NewScanner(strings.NewReader(test.events))}
			result, err := s.finishTurn("thread", "turn", !test.otherProvider)
			if err != nil || (result.Limit != nil) != test.limited || (result.Decision != nil) != test.decision {
				t.Fatalf("result %+v, error %v", result, err)
			}
			if test.limited && (result.Limit.ID != "codex" || result.Limit.Account == "" || result.Limit.Windows != 1 || !strings.Contains(sent.String(), "account/rateLimits/read")) {
				t.Fatalf("missing limit metadata: %+v", result.Limit)
			}
			if !test.limited && !test.decision && result.Failure == "" {
				t.Fatal("expected tool error")
			}
			if test.otherProvider && sent.Len() != 0 {
				t.Fatal("queried the ChatGPT account for another provider")
			}
		})
	}
}

func TestLiveRateLimitRead(t *testing.T) {
	if os.Getenv("ARIADFLOW_CODEX_SMOKE") != "1" {
		t.Skip("set ARIADFLOW_CODEX_SMOKE=1 for a read-only ChatGPT quota check")
	}
	usage, err := (Client{}).Read(t.Context(), "default")
	if err != nil {
		t.Fatal(err)
	}
	for _, bucket := range usage.Buckets {
		if valid(bucket.Primary) || valid(bucket.Secondary) {
			return
		}
	}
	t.Fatal("no ChatGPT quota with complete window fields")
}
