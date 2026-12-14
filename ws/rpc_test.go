package ws

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/valyala/fastjson"
)

func TestNotificationUsesParamsBeforeReturn(t *testing.T) {
	rpc := NewJSONRPC2()
	got := ""
	rpc.RegisterMethodFunc("notify", func(params *fastjson.Value) (interface{}, error) {
		got = string(params.GetStringBytes("value"))
		return nil, nil
	})
	response, err := rpc.HandleMessage([]byte(`{"jsonrpc":"2.0","method":"notify","params":{"value":"hello"}}`))
	if err != nil || response != nil || got != "hello" {
		t.Fatalf("response=%s err=%v got=%q", response, err, got)
	}
}

func TestHandleMessageContextCancellationStopsBatch(t *testing.T) {
	rpc := NewJSONRPC2()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	called := 0
	rpc.RegisterMethodContext("cancel", func(got context.Context, arena *fastjson.Arena, params *fastjson.Value) (interface{}, error) {
		if got != ctx {
			t.Error("method did not receive request context")
		}
		cancel()
		return nil, nil
	})
	rpc.RegisterMethodFunc("next", func(params *fastjson.Value) (interface{}, error) {
		called++
		return true, nil
	})
	response, err := rpc.HandleMessageContext(ctx, []byte(`[
		{"jsonrpc":"2.0","method":"cancel"},
		{"jsonrpc":"2.0","method":"next","id":1}
	]`))
	if response != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("response=%s err=%v", response, err)
	}
	if called != 0 {
		t.Fatal("canceled batch invoked the next method")
	}

	response, err = rpc.HandleMessageContext(ctx, []byte(`{"jsonrpc":"2.0","method":"next","id":1}`))
	if response != nil || !errors.Is(err, context.Canceled) || called != 0 {
		t.Fatalf("canceled request: response=%s err=%v called=%d", response, err, called)
	}
}

func TestHandleMessageContextPassesContextAndReturnsResult(t *testing.T) {
	type key struct{}
	rpc := NewJSONRPC2()
	rpc.RegisterMethodContext("echo", func(ctx context.Context, arena *fastjson.Arena, params *fastjson.Value) (interface{}, error) {
		caller, _ := ctx.Value(key{}).(string)
		return map[string]string{
			"caller": caller,
			"value":  string(params.GetStringBytes("value")),
		}, nil
	})
	ctx := context.WithValue(context.Background(), key{}, "test")
	response, err := rpc.HandleMessageContext(ctx, []byte(`{"jsonrpc":"2.0","method":"echo","params":{"value":"hello"},"id":1}`))
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		ID     int               `json:"id"`
		Result map[string]string `json:"result"`
	}
	if err := json.Unmarshal(response, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.ID != 1 || decoded.Result["caller"] != "test" || decoded.Result["value"] != "hello" {
		t.Fatalf("unexpected response: %s", response)
	}
}

func TestRequestFieldValidation(t *testing.T) {
	rpc := NewJSONRPC2()
	called := 0
	rpc.RegisterMethodFunc("test", func(params *fastjson.Value) (interface{}, error) {
		called++
		return true, nil
	})
	for _, request := range []string{
		`{"jsonrpc":"2.0","method":"test","id":{}}`,
		`{"jsonrpc":"2.0","method":"test","id":[]}`,
		`{"jsonrpc":"2.0","method":"test","id":true}`,
		`{"jsonrpc":"2.0","method":"test","id":1,"params":null}`,
		`{"jsonrpc":"2.0","method":"test","params":"bad"}`,
	} {
		response, err := rpc.HandleMessage([]byte(request))
		if err != nil || !strings.Contains(string(response), `"code":-32600`) {
			t.Errorf("request %s: response=%s err=%v", request, response, err)
		}
	}
	if called != 0 {
		t.Fatalf("invalid requests invoked method %d times", called)
	}
	for _, request := range []string{
		`{"jsonrpc":"2.0","method":"test","id":null}`,
		`{"jsonrpc":"2.0","method":"test","id":"abc","params":{}}`,
		`{"jsonrpc":"2.0","method":"test","id":1,"params":[]}`,
	} {
		response, err := rpc.HandleMessage([]byte(request))
		if err != nil || !json.Valid(response) || !strings.Contains(string(response), `"result":true`) {
			t.Errorf("request %s: response=%s err=%v", request, response, err)
		}
	}
}

func TestRegisteredPing(t *testing.T) {
	rpc := NewJSONRPC2()
	rpc.RegisterTestService()
	response, err := rpc.HandleMessage([]byte(`{"jsonrpc":"2.0","method":"ping","id":1}`))
	if err != nil || !strings.Contains(string(response), `"result":"pong"`) {
		t.Fatalf("response=%s err=%v", response, err)
	}
	response, err = rpc.HandleMessage([]byte(`{"jsonrpc":"2.0","method":"echo","id":2}`))
	if err != nil || !strings.Contains(string(response), `"result":null`) {
		t.Fatalf("echo response=%s err=%v", response, err)
	}
}
