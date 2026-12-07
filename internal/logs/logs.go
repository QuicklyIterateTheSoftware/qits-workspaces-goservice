// Package logs makes the service's loggers. Every value is written as a plain string or number:
// the OTLP bridge writes a UUID as a list of bytes and a named string type as "unhandled: (T) v",
// so Plain turns a Stringer into its String and a named string or number into its base type.
package logs

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"

	"qits.wohlben.eu/qits-integrations-golib/telemetry"
)

// Logger is telemetry.Logger(name), with plain values.
func Logger(name string) *slog.Logger { return Plain(telemetry.Logger(name)) }

// Plain wraps l so that every value it logs is plain.
func Plain(l *slog.Logger) *slog.Logger { return slog.New(handler{l.Handler()}) }

type handler struct{ next slog.Handler }

func (h handler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h handler) Handle(ctx context.Context, r slog.Record) error {
	out := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	r.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(plainAttr(a))
		return true
	})
	return h.next.Handle(ctx, out)
}

func (h handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	plain := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		plain[i] = plainAttr(a)
	}
	return handler{h.next.WithAttrs(plain)}
}

func (h handler) WithGroup(name string) slog.Handler { return handler{h.next.WithGroup(name)} }

func plainAttr(a slog.Attr) slog.Attr {
	v := a.Value.Resolve()
	if v.Kind() == slog.KindGroup {
		group := v.Group()
		plain := make([]any, len(group))
		for i, g := range group {
			plain[i] = plainAttr(g)
		}
		return slog.Group(a.Key, plain...)
	}
	if v.Kind() != slog.KindAny {
		return slog.Attr{Key: a.Key, Value: v}
	}
	return slog.Attr{Key: a.Key, Value: plainValue(v.Any())}
}

// plainValue is x as a string or number slog writes as such. An error, a byte slice and a slice
// of plain values stay as they are; a slice of Stringers becomes a slice of strings.
func plainValue(x any) slog.Value {
	switch v := x.(type) {
	case nil:
		return slog.AnyValue(nil)
	case error, []byte:
		return slog.AnyValue(v)
	case fmt.Stringer:
		rv := reflect.ValueOf(v)
		if rv.Kind() == reflect.Pointer && rv.IsNil() {
			return slog.StringValue("")
		}
		return slog.StringValue(v.String())
	}
	rv := reflect.ValueOf(x)
	switch rv.Kind() {
	case reflect.String:
		return slog.StringValue(rv.String())
	case reflect.Bool:
		return slog.BoolValue(rv.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return slog.Int64Value(rv.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return slog.Uint64Value(rv.Uint())
	case reflect.Float32, reflect.Float64:
		return slog.Float64Value(rv.Float())
	case reflect.Pointer:
		if rv.IsNil() {
			return slog.AnyValue(nil)
		}
		return plainValue(rv.Elem().Interface())
	case reflect.Slice, reflect.Array:
		if rv.Type().Elem().Implements(reflect.TypeFor[fmt.Stringer]()) {
			out := make([]string, rv.Len())
			for i := range out {
				if e := rv.Index(i); !(e.Kind() == reflect.Pointer && e.IsNil()) {
					out[i] = e.Interface().(fmt.Stringer).String()
				}
			}
			return slog.AnyValue(out)
		}
	}
	return slog.AnyValue(x)
}
