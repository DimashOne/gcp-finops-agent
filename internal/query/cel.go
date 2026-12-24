package query

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/common/types/traits"
)

const (
	// MaxInlineBytes is the largest payload returned as is. A larger one returns a schema summary
	// until a CEL expression makes it smaller.
	MaxInlineBytes = 32 * 1024
	// DefaultCostLimit bounds CEL runtime evaluation steps to prevent DoS.
	DefaultCostLimit = 250_000

	maxExpression = 16 << 10
	maxOutput     = 100_000 // values in one result
	maxOutputText = 1 << 20 // bytes of text in one result
	maxDepth      = 32
	evalTimeout   = 3 * time.Second
)

// EvalCEL evaluates a sandboxed CEL expression against a JSON-compatible value bound to `data`.
// When data is nil, the expression acts as a pure deterministic calculator.
// Whole numbers may be mixed with decimals, as in `1.5 * 2`, which plain CEL rejects.
func EvalCEL(ctx context.Context, expr string, data any) (any, error) {
	if len(expr) > maxExpression {
		return nil, fmt.Errorf("the expression is longer than %d bytes", maxExpression)
	}
	ctx, cancel := context.WithTimeout(ctx, evalTimeout)
	defer cancel()
	out, err := evalCEL(ctx, expr, data)
	if err != nil && strings.Contains(err.Error(), "overload") {
		if retried, retryErr := evalCEL(ctx, decimalLiterals(expr), data); retryErr == nil {
			return retried, nil
		}
	}
	return out, err
}

// celToken matches strings, list indexes, and names first, so that only bare numbers are left.
var celToken = regexp.MustCompile(`"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[\w\])]\s*\[\s*\d+\s*\]|[A-Za-z_]\w*|\d+(?:\.\d+)?(?:[eE][+-]?\d+)?\w*`)

var wholeNumber = regexp.MustCompile(`^\d+$`)

func decimalLiterals(expr string) string {
	return celToken.ReplaceAllStringFunc(expr, func(token string) string {
		if wholeNumber.MatchString(token) {
			return token + ".0"
		}
		return token
	})
}

func evalCEL(ctx context.Context, expr string, data any) (any, error) {
	env, err := cel.NewEnv(
		cel.Variable("data", cel.DynType),
		cel.Function("sum",
			cel.Overload("sum_list_double",
				[]*cel.Type{cel.ListType(cel.DynType)},
				cel.DoubleType,
				cel.UnaryBinding(func(arg ref.Val) ref.Val {
					return aggregateNumbers(arg, "sum")
				}),
			),
		),
		cel.Function("avg",
			cel.Overload("avg_list_double",
				[]*cel.Type{cel.ListType(cel.DynType)},
				cel.DoubleType,
				cel.UnaryBinding(func(arg ref.Val) ref.Val {
					return aggregateNumbers(arg, "avg")
				}),
			),
		),
		cel.Function("round2",
			cel.Overload("round2_int", []*cel.Type{cel.IntType}, cel.DoubleType,
				cel.UnaryBinding(func(arg ref.Val) ref.Val { return arg.ConvertToType(types.DoubleType) }),
			),
			cel.Overload("round2_double",
				[]*cel.Type{cel.DoubleType},
				cel.DoubleType,
				cel.UnaryBinding(func(arg ref.Val) ref.Val {
					v, ok := toFloat64(arg.Value())
					if !ok {
						return types.NewErr("round2 expects a number")
					}
					return types.Double(math.Round(v*100) / 100)
				}),
			),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("create CEL env: %w", err)
	}

	ast, iss := env.Compile(expr)
	if iss != nil && iss.Err() != nil {
		return nil, fmt.Errorf("compile CEL %q: %w", expr, iss.Err())
	}

	prg, err := env.Program(ast, cel.CostLimit(DefaultCostLimit), cel.CostTracking(listCost{}), cel.InterruptCheckFrequency(100))
	if err != nil {
		return nil, fmt.Errorf("build CEL program: %w", err)
	}

	if data == nil {
		data = map[string]any{}
	}
	out, _, err := prg.ContextEval(ctx, map[string]any{"data": data})
	if err != nil {
		return nil, fmt.Errorf("eval CEL: %w", err)
	}

	return celToGo(out)
}

// listCost charges sum and avg for every item. Without it they count as one step.
type listCost struct{}

func (listCost) CallCost(function, _ string, args []ref.Val, _ ref.Val) *uint64 {
	if (function != "sum" && function != "avg") || len(args) != 1 {
		return nil
	}
	list, ok := args[0].(traits.Sizer)
	if !ok {
		return nil
	}
	n, _ := list.Size().Value().(int64)
	cost := uint64(n) + 1
	return &cost
}

func aggregateNumbers(arg ref.Val, op string) ref.Val {
	items, ok := arg.(traits.Lister)
	if !ok {
		return types.NewErr("%s expects a list", op)
	}
	var total float64
	var count int
	for it := items.Iterator(); it.HasNext() == types.True; {
		if f, ok := toFloat64(it.Next().Value()); ok {
			total += f
			count++
		}
	}
	if op == "avg" {
		if count == 0 {
			return types.Double(0)
		}
		return types.Double(total / float64(count))
	}
	return types.Double(total)
}

func toFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

// celToGo copies a CEL result into plain Go values. A short expression can build a value that repeats
// one list or text many times, so the copy has a size limit.
func celToGo(v ref.Val) (any, error) {
	return copyValue(v, &budget{values: maxOutput, text: maxOutputText}, maxDepth)
}

var errTooLarge = errors.New("the result is too large; return fewer values")

type budget struct{ values, text int }

func copyValue(v any, left *budget, depth int) (any, error) {
	if left.values--; left.values < 0 || depth < 0 {
		return nil, errTooLarge
	}
	if r, ok := v.(ref.Val); ok {
		if r == nil || r == types.NullValue {
			return nil, nil
		}
		v = r.Value()
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.String:
		if left.text -= rv.Len(); left.text < 0 {
			return nil, errTooLarge
		}
	case reflect.Slice:
		out := make([]any, 0, min(rv.Len(), left.values))
		for i := range rv.Len() {
			item, err := copyValue(rv.Index(i).Interface(), left, depth-1)
			if err != nil {
				return nil, err
			}
			out = append(out, item)
		}
		return out, nil
	case reflect.Map:
		out := make(map[string]any)
		for iter := rv.MapRange(); iter.Next(); {
			k := iter.Key().Interface()
			if rk, ok := k.(ref.Val); ok {
				k = rk.Value()
			}
			item, err := copyValue(iter.Value().Interface(), left, depth-1)
			if err != nil {
				return nil, err
			}
			name := fmt.Sprint(k)
			if left.text -= len(name); left.text < 0 {
				return nil, errTooLarge
			}
			out[name] = item
		}
		return out, nil
	}
	return v, nil
}

// ShapeResponse returns payload verbatim if <= MaxInlineBytes, or a compact schema summary
// instructing the caller to re-query with a CEL expression.
func ShapeResponse(payload any, celExpr string) (map[string]any, error) {
	target := payload
	if celExpr != "" {
		res, err := EvalCEL(context.Background(), celExpr, payload)
		if err != nil {
			return map[string]any{
				"error":  err.Error(),
				"schema": InferSchema(payload, 3),
			}, nil
		}
		target = res
	}

	raw, err := json.Marshal(target)
	if err != nil {
		return nil, fmt.Errorf("marshal shaped response: %w", err)
	}
	if len(raw) <= MaxInlineBytes {
		return map[string]any{
			"cropped": celExpr != "",
			"bytes":   len(raw),
			"data":    target,
		}, nil
	}

	return map[string]any{
		"truncated": true,
		"bytes":     len(raw),
		"hint":      "Response exceeds 32 KiB. Pass a CEL expression (variable `data`) to filter or aggregate, e.g. `data.items.filter(x, x.cost > 100).map(x, {'name': x.name, 'cost': x.cost})`.",
		"schema":    InferSchema(target, 3),
	}, nil
}

// InferSchema produces a concise structural summary of arbitrary JSON data.
func InferSchema(v any, depth int) any {
	if depth <= 0 || v == nil {
		return fmt.Sprintf("%T", v)
	}
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make(map[string]any, len(keys))
		for _, k := range keys {
			out[k] = InferSchema(x[k], depth-1)
		}
		return out
	case []any:
		summary := map[string]any{"type": "array", "length": len(x)}
		if len(x) > 0 {
			summary["item_schema"] = InferSchema(x[0], depth-1)
		}
		return summary
	case string:
		if len(x) > 48 {
			return fmt.Sprintf("string (e.g. %q...)", x[:48])
		}
		return fmt.Sprintf("string (e.g. %q)", x)
	default:
		return fmt.Sprintf("%T (%v)", v, v)
	}
}
