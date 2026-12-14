package fastjsonrpc

import (
	"bytes"

	"github.com/valyala/fasthttp"
	"github.com/valyala/fastjson"
)

const maxBatchSize = 32

func (p *ServerMap) Handler(ctx *fasthttp.RequestCtx) {
	ctx.Response.Header.Set("Content-Type", "application/json; charset=UTF-8")
	if !ctx.IsPost() {
		ctx.SetStatusCode(fasthttp.StatusMethodNotAllowed)
		ctx.SetBodyString("Method Not Allowed")
		return
	}
	if ct := ctx.Request.Header.ContentType(); len(ct) > 0 && !isJSONContentType(ct) {
		ctx.SetStatusCode(fasthttp.StatusUnsupportedMediaType)
		ctx.SetBodyString("Unsupported Media Type - expected application/json")
		return
	}

	c := getContext()
	c.Ctx = ctx
	defer func() {
		if recover() != nil {
			ctx.Response.ResetBody()
			_, _ = ctx.Write(errInternal)
		}
		putContext(c)
	}()

	p.call(ctx, c)

	_, _ = c.w.WriteTo(ctx)
}

func isJSONContentType(ct []byte) bool {
	ct = bytes.TrimSpace(bytes.ToLower(ct))
	return bytes.HasPrefix(ct, []byte("application/json")) || bytes.HasPrefix(ct, []byte("text/json"))
}

func (p *ServerMap) call(ctx *fasthttp.RequestCtx, c *RequestCtx) {
	var err error
	if c.request, err = c.pr.ParseBytes(ctx.PostBody()); err != nil {
		_, _ = c.w.Write(errParse)
		return
	}

	if c.request.Type() == fastjson.TypeArray {
		var a []*fastjson.Value
		a, _ = c.request.Array()
		if len(a) > maxBatchSize || len(a) == 0 {
			_, _ = c.w.Write(errInvalidRequest)
			return
		}
		p.batch(a, c)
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

	f := p.getFun(string(c.Method))
	if f == nil {
		c.Error = errMethodNotFound
		c.writeError(c.w)
		return
	}
	c.invoke(f)

	if c.Error == nil {
		c.writeResult(c.w)
	} else {
		c.writeError(c.w)
	}
}

// batch runs items sequentially. fasthttp.RequestCtx is not safe for
// concurrent use, and every item shares the request's ctx.
func (p *ServerMap) batch(a []*fastjson.Value, ctx *RequestCtx) {
	bf := getBatchBuffer(len(a))

	for i, sc := range a {
		ct := bf.Ct[i]
		ct.Ctx = ctx.Ctx

		ct.setRequest(sc)
		if !ct.validRequest() {
			_, _ = bf.B[i].Write(errInvalidRequest)
			continue
		}
		f := p.getFun(string(ct.Method))
		if f == nil {
			ct.Error = errMethodNotFound
			ct.writeError(bf.B[i])
			continue
		}

		ct.invoke(f)

		if ct.Error == nil {
			ct.writeResult(bf.B[i])
		} else {
			ct.writeError(bf.B[i])
		}
	}

	_, _ = bf.w.WriteString("[")
	var n int
	for _, b := range bf.B {
		if b.Len() == 0 {
			continue
		}
		if n > 0 {
			_, _ = bf.w.WriteString(",")
		}
		_, _ = b.WriteTo(bf.w)
		n++
	}

	if n > 0 {
		_, _ = bf.w.WriteString("]")
		_, _ = bf.w.WriteTo(ctx.Ctx)
	}

	putBatchBuffer(bf)
}
