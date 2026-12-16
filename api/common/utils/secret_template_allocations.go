package utils

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp/syntax"
	"strconv"
	"strings"
	"text/template"
	"unicode/utf8"
)

const templateMaxElements = int(templateOutputMaxBytes) / 128

func templateAllocationError() error {
	return fmt.Errorf("secret template function exceeds its allocation limit")
}

func boundedTemplateRange(start, stop, step int) ([]int, error) {
	if step == 0 || (step > 0 && start >= stop) || (step < 0 && start <= stop) {
		return []int{}, nil
	}
	distance, stride := uint(stop)-uint(start), uint(step)
	if step < 0 {
		distance, stride = uint(start)-uint(stop), 0-uint(step)
	}
	count := (distance-1)/stride + 1
	if count > uint(templateMaxElements) {
		return nil, templateAllocationError()
	}
	result := make([]int, int(count))
	for i := range result {
		result[i] = start
		if i+1 < len(result) {
			start += step
		}
	}
	return result, nil
}

func boundedTemplateSeq(params ...int) (string, error) {
	start, step, end := 1, 1, 0
	switch len(params) {
	case 1:
		end = params[0]
	case 2:
		start, end = params[0], params[1]
	case 3:
		start, step, end = params[0], params[1], params[2]
	default:
		return "", nil
	}
	increment := 1
	if end < start {
		increment = -1
		if len(params) < 3 {
			step = -1
		} else if step > 0 {
			return "", nil
		}
	}
	stop := end + increment
	if (increment > 0 && stop < end) || (increment < 0 && stop > end) {
		return "", templateAllocationError()
	}
	values, err := boundedTemplateRange(start, stop, step)
	if err != nil {
		return "", err
	}
	var result strings.Builder
	for i, value := range values {
		if i > 0 {
			result.WriteByte(' ')
		}
		result.WriteString(strconv.Itoa(value))
	}
	return result.String(), nil
}

func addBoundedTemplateFunctions(funcs template.FuncMap) {
	funcs["untilStep"] = boundedTemplateRange
	funcs["until"] = func(stop int) ([]int, error) {
		step := 1
		if stop < 0 {
			step = -1
		}
		return boundedTemplateRange(0, stop, step)
	}
	funcs["seq"] = boundedTemplateSeq
	// Include formatting builtins: they allocate before writing to LimitedWriter.
	funcs["printf"] = fmt.Sprintf
	funcs["print"] = fmt.Sprint
	funcs["println"] = fmt.Sprintln
	funcs["html"] = template.HTMLEscaper
	funcs["js"] = template.JSEscaper
	funcs["urlquery"] = template.URLQueryEscaper
	// Bound collection allocation even when a regular expression matches every byte.
	for _, name := range []string{"regexFindAll", "mustRegexFindAll", "regexSplit", "mustRegexSplit"} {
		fn := reflect.ValueOf(funcs[name])
		funcs[name] = reflect.MakeFunc(fn.Type(), func(args []reflect.Value) []reflect.Value {
			mapTemplateArguments(fn.Type(), args, func(_ int, arg reflect.Value) reflect.Value {
				value := arg
				for value.IsValid() && value.Kind() == reflect.Interface {
					value = value.Elem()
				}
				if value.IsValid() && value.Kind() == reflect.Int && (value.Int() < 0 || value.Int() > int64(templateMaxElements)) {
					return reflect.ValueOf(templateMaxElements + 1)
				}
				return arg
			})
			var result []reflect.Value
			if fn.Type().IsVariadic() {
				result = fn.CallSlice(args)
			} else {
				result = fn.Call(args)
			}
			value := result[0]
			for value.IsValid() && value.Kind() == reflect.Interface {
				value = value.Elem()
			}
			if value.IsValid() && (value.Kind() == reflect.Slice || value.Kind() == reflect.Array) && value.Len() > templateMaxElements {
				panic(templateAllocationError())
			}
			return result
		}).Interface()
	}
}

func (b *templateBudget) expansion(base, count, width int) error {
	if base < 0 || count < 0 || width < 0 || base > int(templateOutputMaxBytes) ||
		(count > 0 && width > (int(templateOutputMaxBytes)-base)/count) {
		return templateAllocationError()
	}
	return b.reserve(base + count*width)
}

func (b *templateBudget) beforeCall(name string, args []interface{}, inputSize int) error {
	name = strings.ToLower(strings.TrimPrefix(name, "must"))
	switch name {
	case "repeat":
		return b.expansion(0, max(0, args[0].(int)), len(args[1].(string)))
	case "indent", "nindent":
		value := args[1].(string)
		return b.expansion(len(value)+1, strings.Count(value, "\n")+1, max(0, args[0].(int)))
	case "randalphanum", "randalpha", "randascii", "randnumeric":
		return b.expansion(0, max(0, args[0].(int)), 64)
	case "replace":
		old, replacement, value := args[0].(string), args[1].(string), args[2].(string)
		count := strings.Count(value, old)
		return b.expansion(len(value)-count*len(old), count, len(replacement))
	case "wrapwith":
		return b.expansion(len(args[2].(string)), len(args[2].(string)), max(1, len(args[1].(string))))
	case "join":
		v := reflect.ValueOf(args[1])
		if v.IsValid() && (v.Kind() == reflect.Array || v.Kind() == reflect.Slice) {
			return b.expansion(inputSize, max(0, v.Len()-1), len(args[0].(string)))
		}
	case "split", "splitlist", "splitn":
		value := args[len(args)-1].(string)
		count := strings.Count(value, args[0].(string)) + 1
		if name == "splitn" && args[1].(int) >= 0 {
			count = min(count, args[1].(int))
		}
		return b.expansion(len(value), count, 128)
	case "without":
		// Account for pairwise comparisons of potentially nested values.
		return b.expansion(0, inputSize, len(args))
	case "printf":
		return b.checkPrintf(args[0].(string), args[1:], inputSize)
	case "fromjson":
		decoder := json.NewDecoder(strings.NewReader(args[0].(string)))
		depth, size := 0, 0
		for {
			token, err := decoder.Token()
			if err != nil {
				return nil
			} // Preserve the helper's handling of invalid JSON.
			size += 64
			if s, ok := token.(string); ok {
				size += len(s)
			}
			if d, ok := token.(json.Delim); ok {
				if d == '{' || d == '[' {
					depth++
				} else {
					depth--
				}
			}
			if size > int(templateOutputMaxBytes) || depth > templateValueMaxDepth {
				return templateAllocationError()
			}
		}
	}
	if strings.HasPrefix(name, "regex") && name != "regexquotemeta" {
		pattern := args[0].(string)
		if len(pattern) > 4096 {
			return templateAllocationError()
		}
		re, err := syntax.Parse(pattern, syntax.Perl)
		if err != nil {
			return nil
		} // Preserve regex versus mustRegex error behavior.
		var complexity func(*syntax.Regexp) int
		complexity = func(r *syntax.Regexp) int {
			n := 1 + len(r.Rune)
			for _, child := range r.Sub {
				n = min(n+complexity(child), templateMaxWorkBytes+1)
			}
			if r.Op == syntax.OpRepeat {
				factor := max(1, max(r.Min, r.Max))
				if n > templateMaxWorkBytes/factor {
					return templateMaxWorkBytes + 1
				}
				n *= factor
			}
			return min(n, templateMaxWorkBytes+1)
		}
		cost := complexity(re)
		if cost > b.work/max(1, inputSize) {
			return fmt.Errorf("secret template regex exceeds its work limit")
		}
		if err := b.reserve(cost * max(1, inputSize)); err != nil {
			return err
		}
		if strings.Contains(name, "replaceall") {
			// Both historical argument orders have the same conservative bound.
			a, c := len(args[1].(string)), len(args[2].(string))
			return b.expansion(a+c, a+1, c+1)
		}
	}
	return nil
}

// Follow fmt's width/precision argument selection without formatting anything.
func (b *templateBudget) checkPrintf(format string, args []interface{}, size int) error {
	index, arg, width, verbs := 0, 0, 0, 0
	padding := 0
	elements := make([]int, len(args))
	for i, value := range args {
		elements[i] = templateFormattingElements(reflect.ValueOf(value))
	}
	number := func() (int, error) {
		n := 0
		for index < len(format) && format[index] >= '0' && format[index] <= '9' {
			if n > int(templateOutputMaxBytes)/10 {
				return 0, templateAllocationError()
			}
			n = n*10 + int(format[index]-'0')
			index++
		}
		return n, nil
	}
	argumentIndex := func() (bool, error) {
		if index >= len(format) || format[index] != '[' {
			return false, nil
		}
		index++
		n, err := number()
		if err != nil {
			return false, err
		}
		if index >= len(format) || format[index] != ']' || n < 1 || n > len(args) {
			return false, fmt.Errorf("invalid Secret template formatting argument index")
		}
		index++
		arg = n - 1
		return true, nil
	}
	field := func() error {
		if index >= len(format) || format[index] != '*' {
			n, err := number()
			width = max(width, n)
			return err
		}
		index++
		if arg >= len(args) {
			return fmt.Errorf("missing Secret template formatting width")
		}
		v := reflect.ValueOf(args[arg])
		arg++
		if v.IsValid() && v.CanInt() {
			n := v.Int()
			if n < -templateOutputMaxBytes || n > templateOutputMaxBytes {
				return templateAllocationError()
			}
			width = max(width, max(int(n), -int(n)))
		} else if v.IsValid() && v.CanUint() {
			n := v.Uint()
			if n > uint64(templateOutputMaxBytes) {
				return templateAllocationError()
			}
			width = max(width, int(n))
		}
		return nil
	}
	for index < len(format) {
		if format[index] != '%' {
			index++
			continue
		}
		index++
		verbs++
		width = 0
		for index < len(format) && strings.ContainsRune("#0+- ", rune(format[index])) {
			index++
		}
		afterIndex, err := argumentIndex()
		if err != nil {
			return err
		}
		if index < len(format) && format[index] == '*' {
			afterIndex = false
		}
		if afterIndex && index < len(format) && format[index] >= '0' && format[index] <= '9' {
			return fmt.Errorf("invalid Secret template formatting width")
		}
		if err := field(); err != nil {
			return err
		}
		if index+1 < len(format) && format[index] == '.' {
			if afterIndex {
				return fmt.Errorf("invalid Secret template formatting precision")
			}
			index++
			afterIndex, err = argumentIndex()
			if err != nil {
				return err
			}
			if index < len(format) && format[index] == '*' {
				afterIndex = false
			}
			if err := field(); err != nil {
				return err
			}
		}
		if !afterIndex {
			if _, err := argumentIndex(); err != nil {
				return err
			}
		}
		if index < len(format) {
			if format[index] != '%' && arg < len(args) {
				// fmt applies width and precision recursively to collection elements,
				// including map keys and values, rather than to the collection once.
				count := elements[arg]
				if width > (b.work-padding)/count {
					return templateAllocationError()
				}
				padding += width * count
				arg++
			}
			_, runeSize := utf8.DecodeRuneInString(format[index:])
			index += runeSize
		}
	}
	if len(format) > b.work-padding || (verbs > 0 && 6*size+64 > (b.work-padding-len(format))/verbs) {
		return templateAllocationError()
	}
	return b.reserve(len(format) + padding + verbs*(6*size+64))
}

// Arguments have already passed valueSize, which bounds traversal depth and work.
// Count repeated references separately, as fmt prints each occurrence.
func templateFormattingElements(value reflect.Value) int {
	count := 0
	switch value.Kind() {
	case reflect.Interface, reflect.Pointer:
		if !value.IsNil() {
			count = templateFormattingElements(value.Elem())
		}
	case reflect.Map:
		iter := value.MapRange()
		for iter.Next() {
			count += templateFormattingElements(iter.Key()) + templateFormattingElements(iter.Value())
		}
	case reflect.Array, reflect.Slice:
		for i := 0; i < value.Len(); i++ {
			count += templateFormattingElements(value.Index(i))
		}
	case reflect.Struct:
		for i := 0; i < value.NumField(); i++ {
			count += templateFormattingElements(value.Field(i))
		}
	case reflect.Complex64, reflect.Complex128:
		count = 2 // Real and imaginary components are formatted separately.
	}
	return max(1, count)
}
