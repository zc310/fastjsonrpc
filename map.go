package fastjsonrpc

import (
	"errors"
	"go/token"
	"reflect"
	"strings"
	"sync"
)

var typeOfContext = reflect.TypeOf(&RequestCtx{})

type service struct {
	name   string // name of service
	rcvr   reflect.Value
	typ    reflect.Type
	mu     sync.RWMutex
	method map[string]Handler
}

type ServerMap struct {
	serviceMap sync.Map // map[string]*service
}

func (p *ServerMap) Register(rcvr any) error {
	return p.register(rcvr, "", false)
}

func (p *ServerMap) RegisterName(name string, rcvr any) error {
	return p.register(rcvr, name, true)
}

func (p *ServerMap) RegisterHandler(method string, handler Handler) {
	t, ok := p.serviceMap.Load("~")
	if !ok {
		ns := &service{method: make(map[string]Handler)}
		t, _ = p.serviceMap.LoadOrStore("~", ns)
	}
	s := t.(*service)
	s.mu.Lock()
	s.method[method] = handler
	s.mu.Unlock()
}

func (p *ServerMap) register(rcvr any, name string, useName bool) error {
	if rcvr == nil {
		return errors.New("rpc.Register: nil receiver")
	}
	v := reflect.ValueOf(rcvr)
	if v.Kind() == reflect.Ptr && v.IsNil() {
		return errors.New("rpc.Register: nil receiver")
	}

	s := new(service)
	s.typ = reflect.TypeOf(rcvr)
	s.rcvr = v
	sname := name
	if !useName {
		sname = reflect.Indirect(s.rcvr).Type().Name()
	}
	if sname == "" {
		return errors.New("rpc.Register: no service name for type " + s.typ.String())
	}
	if !useName && !token.IsExported(sname) {
		return errors.New("rpc.Register: type " + sname + " is not exported")
	}
	s.name = sname

	s.method = suitableMethods(s)

	if _, dup := p.serviceMap.LoadOrStore(sname, s); dup {
		return errors.New("rpc: service already defined: " + sname)
	}
	return nil
}

func (p *ServerMap) getFun(m string) (h Handler) {
	var serviceName, methodName string
	dot := strings.LastIndex(m, ".")
	if dot < 0 {
		serviceName = "~"
		methodName = m
	} else {
		serviceName = m[:dot]
		methodName = m[dot+1:]
	}

	s, ok := p.serviceMap.Load(serviceName)
	if !ok {
		return
	}
	svc := s.(*service)
	svc.mu.RLock()
	h = svc.method[methodName]
	svc.mu.RUnlock()
	return
}

func suitableMethods(s *service) map[string]Handler {
	methods := make(map[string]Handler)
	for m := 0; m < s.typ.NumMethod(); m++ {
		method := s.typ.Method(m)

		if method.Type.NumIn() != 2 || method.Type.NumOut() != 0 {
			continue
		}

		argType := method.Type.In(1)
		if argType != typeOfContext {
			continue
		}

		methods[method.Name] = func(c *RequestCtx) { method.Func.Call([]reflect.Value{s.rcvr, reflect.ValueOf(c)}) }
	}
	return methods
}
