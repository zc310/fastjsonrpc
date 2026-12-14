package fastjsonrpc

import (
	"github.com/valyala/fasthttp"
	"github.com/valyala/fastjson"
)

func Rpc(h Handler) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		c := getContext()
		defer func() {
			_, _ = c.w.WriteTo(ctx)
			putContext(c)
		}()

		c.Ctx = ctx
		ctx.Response.Header.Set("Content-Type", "application/json; charset=UTF-8")

		var err error
		if c.request, err = c.pr.ParseBytes(ctx.Request.Body()); err != nil {
			_, _ = c.w.Write(errParse)
			return
		}

		if c.request.Type() != fastjson.TypeObject {
			_, _ = c.w.Write(errInvalidRequest)
			return
		}
		c.setRequest(c.request)
		if !c.validRequest() {
			_, _ = c.w.Write(errInvalidRequest)
			return
		}

		c.invoke(h)

		if c.Error == nil {
			c.writeResult(c.w)
		} else {
			c.writeError(c.w)
		}
	}
}

func Get(h Handler) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		c := getContext()
		defer func() {
			_, _ = c.w.WriteTo(ctx)
			putContext(c)
		}()

		c.Ctx = ctx
		ctx.Response.Header.Set("Content-Type", "application/json; charset=UTF-8")
		// null must be copied: the pooled id buffer is appended to later and
		// must never alias this value.
		c.id = append(c.id[:0], "null"...)

		c.invoke(h)

		if c.Error == nil {
			c.writeResult(c.w)
		} else {
			c.writeError(c.w)
		}
	}
}
