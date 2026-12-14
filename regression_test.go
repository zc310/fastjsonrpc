package fastjsonrpc_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	"github.com/valyala/fastjson"
	. "github.com/zc310/fastjsonrpc"
)

func callRaw(h fasthttp.RequestHandler, body string) string {
	ctx := new(fasthttp.RequestCtx)
	ctx.Request.Header.SetMethod(fasthttp.MethodPost)
	ctx.Request.SetBodyString(body)
	h(ctx)
	return string(ctx.Response.Body())
}

func callJSON(t *testing.T, h fasthttp.RequestHandler, body string) string {
	t.Helper()
	return callRaw(h, body)
}

func TestPanicRecovered(t *testing.T) {
	s := new(ServerMap)
	s.RegisterHandler("panic", func(c *RequestCtx) { panic("boom") })
	s.RegisterHandler("ok", func(c *RequestCtx) { c.Result = "ok" })

	body := callJSON(t, s.Handler, `{"jsonrpc":"2.0","method":"panic","id":1}`)
	if !json.Valid([]byte(body)) || !strings.Contains(body, `"code":-32603`) || !strings.Contains(body, `"id":1`) {
		t.Fatalf("single panic: %s", body)
	}

	body = callJSON(t, s.Handler, `[{"jsonrpc":"2.0","method":"panic","id":2},{"jsonrpc":"2.0","method":"ok","id":3}]`)
	if !json.Valid([]byte(body)) || !strings.Contains(body, `"code":-32603`) ||
		!strings.Contains(body, `"id":2`) || !strings.Contains(body, `"id":3`) || !strings.Contains(body, `"result":"ok"`) {
		t.Fatalf("batch panic: %s", body)
	}

	body = callJSON(t, Rpc(func(c *RequestCtx) { panic("boom") }), `{"jsonrpc":"2.0","method":"x","id":4}`)
	if !json.Valid([]byte(body)) || !strings.Contains(body, `"code":-32603`) || !strings.Contains(body, `"id":4`) {
		t.Fatalf("Rpc panic: %s", body)
	}

	body = callJSON(t, Get(func(c *RequestCtx) { panic("boom") }), ``)
	if !json.Valid([]byte(body)) || !strings.Contains(body, `"code":-32603`) || !strings.Contains(body, `"id":null`) {
		t.Fatalf("Get panic: %s", body)
	}
}

func TestRegisterHandlerConcurrent(t *testing.T) {
	s := new(ServerMap)
	s.RegisterHandler("ok", func(c *RequestCtx) { c.Result = "ok" })

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 1000; i++ {
			s.RegisterHandler("ok", func(c *RequestCtx) { c.Result = "ok" })
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 1000; i++ {
			_ = callRaw(s.Handler, `{"jsonrpc":"2.0","method":"ok","id":1}`)
		}
	}()
	wg.Wait()
}

func TestBatchRunsSequentially(t *testing.T) {
	s := new(ServerMap)
	var active, maxActive atomic.Int32
	s.RegisterHandler("item", func(c *RequestCtx) {
		n := active.Add(1)
		for {
			m := maxActive.Load()
			if n <= m || maxActive.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(time.Millisecond)
		active.Add(-1)
		c.Result = "ok"
	})

	items := make([]string, 8)
	for i := range items {
		items[i] = fmt.Sprintf(`{"jsonrpc":"2.0","method":"item","id":%d}`, i)
	}
	body := callJSON(t, s.Handler, "["+strings.Join(items, ",")+"]")
	if !json.Valid([]byte(body)) {
		t.Fatalf("invalid batch response: %s", body)
	}
	if got := maxActive.Load(); got != 1 {
		t.Fatalf("batch items ran concurrently: max active = %d", got)
	}
}

func TestPoolDoesNotLeakParams(t *testing.T) {
	rpc := Rpc(func(c *RequestCtx) { c.Result = "ok" })
	_ = callJSON(t, rpc, `{"jsonrpc":"2.0","method":"x","params":{"secret":"alice"},"id":1}`)

	var seen *fastjson.Value
	get := Get(func(c *RequestCtx) { seen = c.Params })
	_ = callJSON(t, get, ``)
	if seen != nil {
		t.Fatalf("stale params leaked to the next request: %s", seen)
	}
}

func TestGetIDDoesNotAliasGlobalNull(t *testing.T) {
	get := Get(func(c *RequestCtx) { c.Result = "ok" })
	s := new(ServerMap)
	s.RegisterHandler("ok", func(c *RequestCtx) { c.Result = "ok" })

	first := callJSON(t, get, ``)
	_ = callJSON(t, s.Handler, `{"jsonrpc":"2.0","method":"ok","id":1}`)
	second := callJSON(t, get, ``)

	for _, body := range []string{first, second} {
		if !json.Valid([]byte(body)) || !strings.Contains(body, `"id":null`) {
			t.Fatalf("corrupted id in response: %s", body)
		}
	}
}

func TestInvalidRequestFields(t *testing.T) {
	s := new(ServerMap)
	called := false
	s.RegisterHandler("ok", func(c *RequestCtx) {
		called = true
		c.Result = "ok"
	})

	for _, request := range []string{
		`{"jsonrpc":"1.0","method":"ok","id":1}`,
		`{"method":"ok","id":1}`,
		`{"jsonrpc":"2.0","method":"ok","id":{}}`,
		`{"jsonrpc":"2.0","method":"ok","id":true}`,
		`{"jsonrpc":"2.0","method":"ok","id":1,"params":false}`,
		`{"jsonrpc":"2.0","method":"ok","id":1,"params":null}`,
		`{"jsonrpc":"2.0","method":1,"id":1}`,
		`[{"jsonrpc":"1.0","method":"ok","id":1}]`,
	} {
		called = false
		body := callJSON(t, s.Handler, request)
		if called {
			t.Errorf("method executed for invalid request %s", request)
		}
		if !strings.Contains(body, `"code":-32600`) {
			t.Errorf("%s => %s", request, body)
		}
	}

	called = false
	body := callJSON(t, Rpc(func(c *RequestCtx) { called = true }), `{"jsonrpc":"1.0","method":"ok","id":1}`)
	if called || !strings.Contains(body, `"code":-32600`) {
		t.Fatalf("Rpc accepted an invalid request: %s", body)
	}
}

func TestParamsUnmarshalWithoutParams(t *testing.T) {
	s := new(ServerMap)
	var got struct {
		Token string `json:"token"`
	}
	s.RegisterHandler("ok", func(c *RequestCtx) {
		if err := c.ParamsUnmarshal(&got); err != nil {
			c.Error = err
		}
		c.Result = got.Token
	})

	body := callJSON(t, s.Handler, `{"jsonrpc":"2.0","method":"ok","token":"injected","id":1}`)
	if !strings.Contains(body, `"result":""`) {
		t.Fatalf("request envelope leaked into params: %s", body)
	}

	body = callJSON(t, s.Handler, `{"jsonrpc":"2.0","method":"ok","params":{"token":"real"},"id":2}`)
	if !strings.Contains(body, `"result":"real"`) {
		t.Fatalf("params were not unmarshaled: %s", body)
	}
}

func TestUnencodableErrorProducesValidJSON(t *testing.T) {
	s := new(ServerMap)
	s.RegisterHandler("ok", func(c *RequestCtx) { c.Error = make(chan int) })

	body := callJSON(t, s.Handler, `{"jsonrpc":"2.0","method":"ok","id":1}`)
	if !json.Valid([]byte(body)) {
		t.Fatalf("invalid JSON for unencodable error: %s", body)
	}
	if !strings.Contains(body, `"code":-32603`) {
		t.Fatalf("unexpected error response: %s", body)
	}
}

type ReturningService struct{}

func (ReturningService) WithReturn(*RequestCtx) error { return nil }
func (ReturningService) NoReturn(*RequestCtx)         {}

func TestRegisterValidation(t *testing.T) {
	s := new(ServerMap)
	if err := s.Register(nil); err == nil {
		t.Fatal("expected an error for a nil receiver")
	}
	var nilService *ReturningService
	if err := s.Register(nilService); err == nil {
		t.Fatal("expected an error for a typed nil receiver")
	}
	if err := s.Register(&ReturningService{}); err != nil {
		t.Fatal(err)
	}

	body := callJSON(t, s.Handler, `{"jsonrpc":"2.0","method":"ReturningService.WithReturn","id":1}`)
	if !strings.Contains(body, `"code":-32601`) {
		t.Fatalf("method with a return value was registered: %s", body)
	}

	body = callJSON(t, s.Handler, `{"jsonrpc":"2.0","method":"ReturningService.NoReturn","id":2}`)
	if !strings.Contains(body, `"result":null`) {
		t.Fatalf("valid method was not called: %s", body)
	}
}

func TestHandlerHTTPValidation(t *testing.T) {
	s := new(ServerMap)
	s.RegisterHandler("ok", func(c *RequestCtx) { c.Result = "ok" })

	ctx := new(fasthttp.RequestCtx)
	ctx.Request.Header.SetMethod(fasthttp.MethodGet)
	s.Handler(ctx)
	if got := ctx.Response.StatusCode(); got != fasthttp.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want %d", got, fasthttp.StatusMethodNotAllowed)
	}

	ctx = new(fasthttp.RequestCtx)
	ctx.Request.Header.SetMethod(fasthttp.MethodPost)
	ctx.Request.Header.SetContentType("text/plain")
	ctx.Request.SetBodyString(`{"jsonrpc":"2.0","method":"ok","id":1}`)
	s.Handler(ctx)
	if got := ctx.Response.StatusCode(); got != fasthttp.StatusUnsupportedMediaType {
		t.Fatalf("text/plain status = %d, want %d", got, fasthttp.StatusUnsupportedMediaType)
	}

	ctx = new(fasthttp.RequestCtx)
	ctx.Request.Header.SetMethod(fasthttp.MethodPost)
	ctx.Request.SetBodyString(`{"jsonrpc":"2.0","method":"ok","id":1}`)
	s.Handler(ctx)
	if got := ctx.Response.StatusCode(); got != fasthttp.StatusOK {
		t.Fatalf("POST status = %d, want %d", got, fasthttp.StatusOK)
	}
	if body := string(ctx.Response.Body()); !strings.Contains(body, `"result":"ok"`) {
		t.Fatalf("unexpected response: %s", body)
	}
}

func TestBatchSizeLimit(t *testing.T) {
	s := new(ServerMap)
	s.RegisterHandler("ok", func(c *RequestCtx) { c.Result = "ok" })

	items := make([]string, 33)
	for i := range items {
		items[i] = fmt.Sprintf(`{"jsonrpc":"2.0","method":"ok","id":%d}`, i)
	}
	body := callJSON(t, s.Handler, "["+strings.Join(items, ",")+"]")
	if !strings.Contains(body, `"code":-32600`) {
		t.Fatalf("oversized batch was accepted: %s", body)
	}
}
