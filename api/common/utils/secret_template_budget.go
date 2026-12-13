package utils

import (
	"fmt"
	"reflect"
	"strings"
	"text/template"
	"text/template/parse"
	"time"
)

const (
	templateMaxSteps      = 10000
	templateMaxWorkBytes  = 8 * int(templateOutputMaxBytes)
	templateValueMaxDepth = 64
)

type templateBudget struct {
	steps, work int
	deadline    time.Time
}

func newTemplateBudget() *templateBudget {
	return &templateBudget{steps: templateMaxSteps, work: templateMaxWorkBytes, deadline: time.Now().Add(2 * time.Second)}
}

func (b *templateBudget) step() (bool, error) {
	b.steps--
	if b.steps < 0 || time.Now().After(b.deadline) {
		return false, fmt.Errorf("Secret template exceeds its execution limit")
	}
	return false, nil
}

func (b *templateBudget) reserve(size int) error {
	if size < 0 || size > b.work {
		return fmt.Errorf("Secret template exceeds its work limit")
	}
	b.work -= size
	return nil
}

// Count expanded values, including shared containers, without invoking methods.
// The depth and size bounds also reject cycles and exponentially shared data.
func (b *templateBudget) valueSize(value interface{}) (int, error) {
	remaining := int(templateOutputMaxBytes)
	var visit func(reflect.Value, int) error
	visit = func(v reflect.Value, depth int) error {
		remaining -= 64
		if remaining < 0 || depth > templateValueMaxDepth {
			return fmt.Errorf("Secret template value exceeds its size or nesting limit")
		}
		if !v.IsValid() {
			return nil
		}
		switch v.Kind() {
		case reflect.Interface, reflect.Ptr:
			if !v.IsNil() {
				return visit(v.Elem(), depth+1)
			}
		case reflect.String:
			remaining -= v.Len()
		case reflect.Map:
			iter := v.MapRange()
			for iter.Next() {
				if err := visit(iter.Key(), depth+1); err != nil {
					return err
				}
				if err := visit(iter.Value(), depth+1); err != nil {
					return err
				}
			}
		case reflect.Array, reflect.Slice:
			for i := 0; i < v.Len(); i++ {
				if err := visit(v.Index(i), depth+1); err != nil {
					return err
				}
			}
		case reflect.Struct:
			for i := 0; i < v.NumField(); i++ {
				if err := visit(v.Field(i), depth+1); err != nil {
					return err
				}
			}
		case reflect.Chan, reflect.Func, reflect.UnsafePointer:
			return fmt.Errorf("Secret template value has unsupported type %s", v.Type())
		}
		if remaining < 0 {
			return fmt.Errorf("Secret template value exceeds its size limit")
		}
		return nil
	}
	err := visit(reflect.ValueOf(value), 0)
	return int(templateOutputMaxBytes) - remaining, err
}

func (b *templateBudget) guard(name string, fn interface{}) interface{} {
	f := reflect.ValueOf(fn)
	t := f.Type()
	inputs := make([]reflect.Type, t.NumIn())
	for i := range inputs {
		inputs[i] = t.In(i)
	}
	errorType := reflect.TypeOf((*error)(nil)).Elem()
	guardType := reflect.FuncOf(inputs, []reflect.Type{t.Out(0), errorType}, t.IsVariadic())
	return reflect.MakeFunc(guardType, func(args []reflect.Value) []reflect.Value {
		fail := func(err error) []reflect.Value {
			return []reflect.Value{reflect.Zero(t.Out(0)), reflect.ValueOf(err)}
		}
		if _, err := b.step(); err != nil {
			return fail(err)
		}
		values := make([]interface{}, 0, len(args))
		for i, arg := range args {
			if t.IsVariadic() && i == len(args)-1 {
				for j := 0; j < arg.Len(); j++ {
					values = append(values, arg.Index(j).Interface())
				}
			} else {
				values = append(values, arg.Interface())
			}
		}
		size, err := b.valueSize(values)
		if err != nil {
			return fail(err)
		}
		if err := b.reserve(size); err != nil {
			return fail(err)
		}
		if err := b.beforeCall(name, values, size); err != nil {
			return fail(err)
		}
		if strings.Contains(strings.ToLower(name), "merge") && sharedTemplateMap(reflect.ValueOf(values), map[uintptr]bool{}) {
			// Independent source trees prevent a merge from creating cycles while
			// it is still traversing aliased source and destination dictionaries.
			mapTemplateArguments(t, args, func(index int, v reflect.Value) reflect.Value {
				if index == 0 {
					return v
				}
				return copyTemplateContainers(v)
			})
		}
		var result []reflect.Value
		if t.IsVariadic() {
			result = f.CallSlice(args)
		} else {
			result = f.Call(args)
		}
		if len(result) == 2 && !result[1].IsNil() {
			return result
		}
		size, err = b.valueSize(result[0].Interface())
		if err != nil {
			return fail(err)
		}
		if err := b.reserve(size); err != nil {
			return fail(err)
		}
		return []reflect.Value{result[0], reflect.Zero(errorType)}
	}).Interface()
}

func mapTemplateArguments(t reflect.Type, args []reflect.Value, transform func(int, reflect.Value) reflect.Value) {
	position := 0
	for i, arg := range args {
		if t.IsVariadic() && i == len(args)-1 {
			values := reflect.MakeSlice(arg.Type(), arg.Len(), arg.Len())
			for j := 0; j < arg.Len(); j++ {
				values.Index(j).Set(transform(position, arg.Index(j)))
				position++
			}
			args[i] = values
		} else {
			args[i] = transform(position, arg)
			position++
		}
	}
}

func parseLimitedTemplate(name, source string, budget *templateBudget) (*template.Template, error) {
	if err := checkTemplateSource(source); err != nil {
		return nil, err
	}
	funcs := filteredFuncMap()
	addBoundedTemplateFunctions(funcs)
	for name, fn := range funcs {
		funcs[name] = budget.guard(name, fn)
	}
	funcs["__secretTemplateStep"] = budget.step
	funcs["__secretTemplateRange"] = func(value interface{}) (interface{}, error) {
		// text/template sorts maps before entering the loop body. Charge that
		// work even if the first iteration immediately breaks or emits nothing.
		size, err := budget.valueSize(value)
		if err == nil {
			err = budget.reserve(size)
		}
		return value, err
	}
	t, err := template.New(name).Funcs(funcs).Parse(source)
	if err != nil {
		return nil, err
	}
	// This guard emits nothing and introduces no variables into the user's scope.
	guard := template.Must(template.New("guard").Funcs(funcs).Parse(`{{if __secretTemplateStep}}{{end}}`)).Tree.Root.Nodes[0]
	rangeGuard := template.Must(template.New("rangeGuard").Funcs(funcs).Parse(`{{__secretTemplateRange}}`)).Tree.Root.Nodes[0].(*parse.ActionNode).Pipe.Cmds[0]
	var instrument func(*parse.ListNode, int) error
	instrument = func(list *parse.ListNode, depth int) error {
		if list == nil {
			return nil
		}
		if depth > templateValueMaxDepth {
			return fmt.Errorf("Secret template exceeds its nesting limit")
		}
		nodes := []parse.Node{guard}
		for _, node := range list.Nodes {
			if _, err := budget.step(); err != nil {
				return err
			}
			var branch *parse.BranchNode
			switch n := node.(type) {
			case *parse.IfNode:
				branch = &n.BranchNode
			case *parse.WithNode:
				branch = &n.BranchNode
			case *parse.RangeNode:
				branch = &n.BranchNode
				n.Pipe.Cmds = append(n.Pipe.Cmds, rangeGuard)
			}
			if branch != nil {
				if err := instrument(branch.List, depth+1); err != nil {
					return err
				}
				if err := instrument(branch.ElseList, depth+1); err != nil {
					return err
				}
			}
			nodes = append(nodes, guard, node)
		}
		list.Nodes = nodes
		return nil
	}
	for _, associated := range t.Templates() {
		if err := instrument(associated.Tree.Root, 0); err != nil {
			return nil, err
		}
	}
	return t, nil
}

// Limit parser work before allocating a syntax tree. Literal text, quoted
// strings and comments do not need the per-byte allowance for template code.
func checkTemplateSource(source string) error {
	if len(source) > 2*int(templateOutputMaxBytes) {
		return fmt.Errorf("Secret template source exceeds its size limit")
	}
	codeLeft, inAction, parens := 64*1024, false, 0
	for i := 0; i < len(source); {
		if !inAction {
			n := strings.Index(source[i:], "{{")
			if n < 0 {
				break
			}
			i += n + 2
			inAction = true
			codeLeft -= 32
		} else if strings.HasPrefix(source[i:], "}}") {
			inAction = false
			i += 2
		} else if strings.HasPrefix(source[i:], "/*") {
			n := strings.Index(source[i+2:], "*/")
			if n < 0 {
				break
			} // The parser reports the unterminated comment.
			i += n + 4
		} else if quote := source[i]; quote == '"' || quote == '\'' || quote == '`' {
			codeLeft -= 32
			i++
			for i < len(source) {
				c := source[i]
				i++
				if c == quote {
					break
				}
				if c == '\\' && quote != '`' && i < len(source) {
					i++
				}
			}
		} else {
			if source[i] == '(' {
				parens++
			} else if source[i] == ')' {
				parens--
			}
			if parens > templateValueMaxDepth {
				return fmt.Errorf("Secret template source exceeds its nesting limit")
			}
			codeLeft--
			i++
		}
		if codeLeft < 0 {
			return fmt.Errorf("Secret template source exceeds its complexity limit")
		}
	}
	return nil
}

func sharedTemplateMap(v reflect.Value, seen map[uintptr]bool) bool {
	if !v.IsValid() {
		return false
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Ptr:
		if !v.IsNil() {
			return sharedTemplateMap(v.Elem(), seen)
		}
	case reflect.Map:
		if v.IsNil() {
			return false
		}
		identity := uintptr(v.UnsafePointer())
		if seen[identity] {
			return true
		}
		seen[identity] = true
		iter := v.MapRange()
		for iter.Next() {
			if sharedTemplateMap(iter.Value(), seen) {
				return true
			}
		}
	case reflect.Array, reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			if sharedTemplateMap(v.Index(i), seen) {
				return true
			}
		}
	}
	return false
}

func copyTemplateContainers(v reflect.Value) reflect.Value {
	if !v.IsValid() {
		return v
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Ptr:
		if v.IsNil() {
			return v
		}
		if v.Kind() == reflect.Ptr {
			result := reflect.New(v.Type().Elem())
			result.Elem().Set(copyTemplateContainers(v.Elem()))
			return result
		}
		result := reflect.New(v.Type()).Elem()
		result.Set(copyTemplateContainers(v.Elem()))
		return result
	case reflect.Map:
		if v.IsNil() {
			return v
		}
		result := reflect.MakeMapWithSize(v.Type(), v.Len())
		iter := v.MapRange()
		for iter.Next() {
			result.SetMapIndex(iter.Key(), copyTemplateContainers(iter.Value()))
		}
		return result
	case reflect.Slice:
		if v.IsNil() {
			return v
		}
		result := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		for i := 0; i < v.Len(); i++ {
			result.Index(i).Set(copyTemplateContainers(v.Index(i)))
		}
		return result
	}
	return v
}
