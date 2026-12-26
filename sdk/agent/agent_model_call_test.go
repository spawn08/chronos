package agent

import (
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/spawn08/chronos/engine/hooks"
	"github.com/spawn08/chronos/engine/model"
	chronostrace "github.com/spawn08/chronos/os/trace"
)

func TestChatRejectsNilModelResponse(t *testing.T) {
	for _, tc := range []struct {
		name     string
		firstErr error
	}{
		{name: "initial call"},
		{name: "retry hook", firstErr: errors.New("first attempt failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &seqTestProvider{replies: []struct {
				resp *model.ChatResponse
				err  error
			}{{err: tc.firstErr}, {}}}
			a := newTestAgent("nil-response", provider)
			if tc.firstErr != nil {
				retry := hooks.NewRetryHook(1)
				retry.SleepFn = func(time.Duration) {}
				a.Hooks = hooks.Chain{retry}
			}
			store := newTestStorage()
			a.Tracer = chronostrace.NewCollector(store)
			resp, err := a.Chat(t.Context(), "hello")
			if resp != nil || err == nil || !strings.Contains(err.Error(), "nil response") {
				t.Fatalf("Chat() = (%v, %v), want nil response error", resp, err)
			}
			if len(store.traces) != 1 {
				t.Fatalf("got %d traces, want one model call", len(store.traces))
			}
			for _, span := range store.traces {
				if !strings.Contains(span.Error, "nil response") {
					t.Errorf("trace error = %q, want nil response error", span.Error)
				}
			}
		})
	}
}

func TestChatRetriesTemporaryNetworkErrorWithoutTimeout(t *testing.T) {
	provider := &seqTestProvider{replies: []struct {
		resp *model.ChatResponse
		err  error
	}{
		{err: fmt.Errorf("lookup: %w", &net.DNSError{IsTemporary: true})},
		{resp: &model.ChatResponse{Content: "retried"}},
	}}
	a := newTestAgent("retry", provider)
	resp, err := a.Chat(t.Context(), "hello")
	if err != nil || resp == nil || resp.Content != "retried" || provider.i != 2 {
		t.Fatalf("Chat() = (%v, %v), calls = %d; want success on second attempt", resp, err, provider.i)
	}
}
