package query

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/operators"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/common/types/traits"
	"cel.dev/cel-go/interpreter"

	"gcp-finops-agent/internal/finops"
)

const (
	// DefaultCostLimit bounds CEL runtime evaluation steps to prevent DoS.
	DefaultCostLimit = 250_000

	maxExpression = 16 << 10
	maxOutput     = 100_000 // values in one result
	maxOutputText = 1 << 20 // bytes of text in one result
	maxDepth      = 32
	maxMatchText  = 1 << 10
	maxPattern    = 100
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
					return types.Double(finops.Round2(v))
				}),
			),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("create CEL env: %w", err)
	}

	// Without a type check: types can grow twice with every nested map, and the check has no time limit.
	ast, iss := env.Parse(expr)
	if iss != nil && iss.Err() != nil {
		return nil, fmt.Errorf("compile CEL %q: %w", expr, iss.Err())
	}

	prg, err := env.Program(ast, cel.CostLimit(DefaultCostLimit), cel.CostTracking(listCost{}), cel.CustomDecoratorV2(limitCalls), cel.InterruptCheckFrequency(100))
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

// valueSize counts the values inside v and stops at the limit. A short expression can build a list that
// holds itself many times over, so anything that walks a whole value must check this first.
func valueSize(v ref.Val, limit int) int {
	n := 1
	add := func(item ref.Val) bool {
		n += valueSize(item, limit-n)
		return n < limit
	}
	switch x := v.(type) {
	case types.String:
		return 1 + len(x)/64
	case traits.Mapper:
		for it := x.Iterator(); it.HasNext() == types.True; {
			key := it.Next()
			if !add(key) || !add(x.Get(key)) {
				break
			}
		}
	case traits.Lister:
		for it := x.Iterator(); it.HasNext() == types.True; {
			if !add(it.Next()) {
				break
			}
		}
	}
	return n
}

// comparedSize is the work of ==, != and in. A key lookup in a map does not walk the map.
func comparedSize(function string, args []ref.Val) int {
	size := valueSize(args[0], DefaultCostLimit)
	if _, isMap := args[1].(traits.Mapper); isMap && function == operators.In {
		return size
	}
	return size + valueSize(args[1], DefaultCostLimit)
}

// limitCalls checks the size before a comparison or a match. CEL adds up the cost only after a call, and a
// running comparison cannot be stopped.
func limitCalls(node interpreter.InterpretableV2) (interpreter.InterpretableV2, error) {
	call, ok := node.(interpreter.InterpretableCall)
	if !ok || len(call.Args()) != 2 {
		return node, nil
	}
	var compare func(a, b ref.Val) ref.Val
	switch call.Function() {
	case operators.Equals:
		compare = types.Equal
	case operators.NotEquals:
		compare = func(a, b ref.Val) ref.Val { return types.Bool(types.Equal(a, b) != types.True) }
	case operators.In:
		compare = func(a, b ref.Val) ref.Val {
			if list, ok := b.(traits.Container); ok {
				return list.Contains(a)
			}
			return types.MaybeNoSuchOverloadErr(b)
		}
	case "matches": // a running match cannot be stopped either
		return interpreter.NewCall(node.ID(), call.Function(), call.OverloadID(), call.Args(), func(args ...ref.Val) ref.Val {
			text, ok := args[0].(types.String)
			pattern, ok2 := args[1].(types.String)
			if !ok || !ok2 {
				return types.MaybeNoSuchOverloadErr(args[0])
			}
			if len(text) > maxMatchText || len(pattern) > maxPattern || strings.Contains(string(pattern), "{") {
				return types.NewErr("matches takes short text and a short pattern without {n}; use contains")
			}
			return text.Match(pattern)
		}), nil
	default:
		return node, nil
	}
	return interpreter.NewCall(node.ID(), call.Function(), call.OverloadID(), call.Args(), func(args ...ref.Val) ref.Val {
		if comparedSize(call.Function(), args) >= DefaultCostLimit {
			return types.NewErr("the values are too large to compare")
		}
		return compare(args[0], args[1])
	}), nil
}

// listCost charges sum, avg and comparisons for every value they read. Without it they count as one step.
type listCost struct{}

func (listCost) CallCost(function, _ string, args []ref.Val, _ ref.Val) *uint64 {
	var cost uint64
	switch {
	case (function == "sum" || function == "avg") && len(args) == 1:
		list, ok := args[0].(traits.Sizer)
		if !ok {
			return nil
		}
		n, _ := list.Size().Value().(int64)
		cost = uint64(n) + 1
	case (function == operators.Equals || function == operators.NotEquals || function == operators.In) && len(args) == 2:
		cost = uint64(comparedSize(function, args)) / 2
	default:
		return nil
	}
	return &cost
}

func aggregateNumbers(arg ref.Val, op string) ref.Val {
	items, ok := arg.(traits.Lister)
	if !ok {
		return types.NewErr("%s expects a list", op)
	}
	if n, _ := items.Size().Value().(int64); n > DefaultCostLimit {
		return types.NewErr("%s got a list that is too long", op)
	}
	var total float64
	var count int
	for it := items.Iterator(); it.HasNext() == types.True; {
		item := it.Next()
		if _, isList := item.(traits.Sizer); isList {
			continue
		}
		if f, ok := toFloat64(item.Value()); ok {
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

func copyValue(v ref.Val, left *budget, depth int) (any, error) {
	if left.values--; left.values < 0 || depth < 0 {
		return nil, errTooLarge
	}
	switch x := v.(type) {
	case nil, types.Null:
		return nil, nil
	case types.String:
		if left.text -= len(x); left.text < 0 {
			return nil, errTooLarge
		}
	case types.Bytes:
		if left.text -= len(x); left.text < 0 {
			return nil, errTooLarge
		}
	case traits.Mapper:
		out := make(map[string]any)
		for it := x.Iterator(); it.HasNext() == types.True; {
			key := it.Next()
			name, err := copyValue(key, left, 0)
			if err != nil {
				return nil, err
			}
			if out[fmt.Sprint(name)], err = copyValue(x.Get(key), left, depth-1); err != nil {
				return nil, err
			}
		}
		return out, nil
	case traits.Lister:
		out := []any{}
		for it := x.Iterator(); it.HasNext() == types.True; {
			item, err := copyValue(it.Next(), left, depth-1)
			if err != nil {
				return nil, err
			}
			out = append(out, item)
		}
		return out, nil
	}
	return v.Value(), nil
}

// EvalJSON is EvalCEL with the data given as JSON text. Blank text means no data.
func EvalJSON(ctx context.Context, expr, dataJSON string) (any, error) {
	var data any
	if strings.TrimSpace(dataJSON) != "" {
		if err := json.Unmarshal([]byte(dataJSON), &data); err != nil {
			return nil, fmt.Errorf("invalid data_json: %w", err)
		}
	}
	return EvalCEL(ctx, expr, data)
}
