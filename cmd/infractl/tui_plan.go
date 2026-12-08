package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/charmbracelet/x/ansi"
	"github.com/galleybytes/infrakube/pkg/platform"
)

var tuiPlanIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)

func tuiPlanAction(actions []string) (symbol, description string) {
	if len(actions) == 2 {
		if actions[0] == "delete" && actions[1] == "create" {
			return "-/+", "must be replaced (destroy, then create)"
		}
		if actions[0] == "create" && actions[1] == "delete" {
			return "+/-", "must be replaced (create, then destroy)"
		}
	}
	if len(actions) == 1 {
		switch actions[0] {
		case "create":
			return "+", "will be created"
		case "update":
			return "~", "will be updated in-place"
		case "delete":
			return "-", "will be destroyed"
		case "read":
			return "<=", "will be read"
		case "forget":
			return ">", "will be removed from state, not destroyed"
		case "no-op":
			return "=", "is unchanged"
		}
	}
	if len(actions) == 0 {
		return "?", "has no published action"
	}
	return "?", "has actions: " + strings.Join(actions, ", ")
}

func tuiPlanSummary(run *platform.Run) string {
	if run == nil {
		return "Plan not published."
	}
	add, update, destroy, read, other := 0, 0, 0, 0, 0
	for _, change := range run.Changes {
		symbol, _ := tuiPlanAction(change.Actions)
		switch symbol {
		case "+":
			add++
		case "~":
			update++
		case "-":
			destroy++
		case "-/+", "+/-":
			add++
			destroy++
		case "<=":
			read++
		case "=":
		default:
			other++
		}
	}
	if add+update+destroy+read+other == 0 {
		return "No resource changes published."
	}
	summary := "Plan: " + tuiGood.Render(fmt.Sprintf("%d to add", add)) + ", " +
		tuiWarn.Render(fmt.Sprintf("%d to change", update)) + ", " + tuiBad.Render(fmt.Sprintf("%d to destroy", destroy)) + "."
	if read > 0 {
		summary += fmt.Sprintf(" %d to read.", read)
	}
	if other > 0 {
		summary += fmt.Sprintf(" %d other actions.", other)
	}
	return summary
}

type tuiPlanValue struct {
	value     any
	published bool
}

type tuiPlanRenderer struct {
	ui    *terminalUI
	lines []string
}

func (u *terminalUI) resourcePlan(change platform.Change, width int) string {
	p := tuiPlanRenderer{ui: u}
	symbol, description := tuiPlanAction(change.Actions)
	p.line(symbol, 0, "# "+u.line(change.Address)+" "+u.line(description))
	p.line("", 0, "# Published preview; private and unpublished values are omitted.")
	p.lines = append(p.lines, "")
	p.line(symbol, 0, tuiPlanResource(u.line(change.Address))+" {")
	decode := func(raw json.RawMessage) (tuiPlanValue, error) {
		if len(bytes.TrimSpace(raw)) == 0 {
			return tuiPlanValue{}, nil
		}
		if !json.Valid(raw) {
			return tuiPlanValue{}, fmt.Errorf("invalid published JSON evidence")
		}
		var value any
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if err := decoder.Decode(&value); err != nil {
			return tuiPlanValue{}, err
		}
		return tuiPlanValue{value, true}, nil
	}
	before, beforeErr := decode(change.Before)
	after, afterErr := decode(change.After)
	if beforeErr != nil || afterErr != nil {
		p.line("?", 1, "# Invalid published JSON evidence; this resource cannot be rendered.")
	} else if symbol == "+" || symbol == "-" || symbol == "<=" {
		value := after
		if symbol == "-" {
			value = before
		}
		if fields, ok := value.value.(map[string]any); ok {
			if len(fields) > 0 {
				p.object(tuiPlanValue{}, value, 1, symbol)
			} else {
				p.line("", 1, "# Attribute values not published.")
			}
		} else if value.published && value.value != nil {
			p.line("?", 1, "# Published resource values are not an attribute object.")
		} else {
			p.line("", 1, "# Attribute values not published.")
		}
	} else if beforeMap, ok := before.value.(map[string]any); ok || !before.published || before.value == nil {
		afterMap, afterOK := after.value.(map[string]any)
		if afterOK || !after.published || after.value == nil {
			if len(beforeMap)+len(afterMap) == 0 {
				p.line("", 1, "# No changed attribute values in the published preview.")
			} else {
				p.object(before, after, 1, "")
			}
		} else {
			p.line("?", 1, "# Published resource values are not an attribute object.")
		}
	} else {
		p.line("?", 1, "# Published resource values are not an attribute object.")
	}
	p.line("", 0, "}")
	return ansi.Wrap(strings.Join(p.lines, "\n"), max(1, width), "")
}

func (p *tuiPlanRenderer) line(symbol string, depth int, text string) {
	style := tuiInk
	switch symbol {
	case "+":
		style = tuiGood
	case "-":
		style = tuiBad
	case "~", "-/+", "+/-", "?":
		style = tuiWarn
	case "<=", ">":
		style = tuiBlue
	default:
		if strings.HasPrefix(text, "#") {
			style = tuiMuted
		}
	}
	if symbol == "" {
		symbol = " "
	}
	p.lines = append(p.lines, style.Render(strings.Repeat("  ", depth)+symbol+" "+text))
}

func (p *tuiPlanRenderer) literal(value tuiPlanValue) string {
	if !value.published {
		return "(not published)"
	}
	if text, ok := value.value.(string); ok {
		return strconv.Quote(p.ui.safe(text))
	}
	raw, err := json.Marshal(value.value)
	if err != nil {
		return "(invalid published value)"
	}
	return p.ui.safe(string(raw))
}

func (p *tuiPlanRenderer) key(value string) string {
	value = p.ui.line(value)
	if tuiPlanIdentifier.MatchString(value) {
		return value
	}
	return strconv.Quote(value)
}

func (p *tuiPlanRenderer) object(before, after tuiPlanValue, depth int, operation string) {
	left, _ := before.value.(map[string]any)
	right, _ := after.value.(map[string]any)
	keys := make(map[string]bool, len(left)+len(right))
	for key := range left {
		keys[key] = true
	}
	for key := range right {
		keys[key] = true
	}
	names := make([]string, 0, len(keys))
	padding := 0
	for key := range keys {
		names = append(names, key)
		padding = max(padding, min(32, len(p.key(key))))
	}
	sort.Strings(names)
	hidden := 0
	for _, key := range names {
		old, oldOK := left[key]
		next, nextOK := right[key]
		if operation == "" && oldOK && nextOK && reflect.DeepEqual(old, next) {
			hidden++
			continue
		}
		label := fmt.Sprintf("%-*s = ", padding, p.key(key))
		p.value(label, tuiPlanValue{old, oldOK}, tuiPlanValue{next, nextOK}, depth, operation)
	}
	if hidden > 0 {
		p.line("", depth, fmt.Sprintf("# (%d unchanged attributes hidden)", hidden))
	}
}

func (p *tuiPlanRenderer) value(label string, before, after tuiPlanValue, depth int, operation string) {
	if depth > 32 {
		p.line("?", depth, label+"(nested content omitted at display depth limit)")
		return
	}
	if operation != "" {
		switch value := after.value.(type) {
		case map[string]any:
			p.line(operation, depth, label+"{")
			p.object(tuiPlanValue{}, after, depth+1, operation)
			p.line("", depth, "}")
			return
		case []any:
			p.line(operation, depth, label+"[")
			for _, child := range value {
				p.value("", tuiPlanValue{}, tuiPlanValue{child, true}, depth+1, operation)
			}
			p.line("", depth, "]")
			return
		case string:
			if strings.Contains(value, "\n") {
				p.multiline(label, "", value, depth, operation)
				return
			}
		}
		p.line(operation, depth, label+p.literal(after))
		return
	}
	if before.published && after.published {
		if _, ok := before.value.(map[string]any); ok {
			if _, ok := after.value.(map[string]any); ok {
				p.line("~", depth, label+"{")
				p.object(before, after, depth+1, "")
				p.line("", depth, "}")
				return
			}
		}
		if left, ok := before.value.([]any); ok {
			if right, ok := after.value.([]any); ok {
				p.line("~", depth, label+"[")
				p.list(left, right, depth+1)
				p.line("", depth, "]")
				return
			}
		}
		if left, ok := before.value.(string); ok {
			if right, ok := after.value.(string); ok && strings.Contains(left+right, "\n") {
				p.multiline(label, left, right, depth, "")
				return
			}
		}
	}
	// A missing projected attribute is not evidence of deletion or an unknown value.
	switch before.value.(type) {
	case map[string]any, []any:
		p.line("~", depth, label+"(published value changes)")
		oldMarker, newMarker := "-", "+"
		if !after.published {
			oldMarker, newMarker = " ", " "
		}
		p.value("before = ", tuiPlanValue{}, before, depth+1, oldMarker)
		p.value("after = ", tuiPlanValue{}, after, depth+1, newMarker)
		return
	}
	if _, ok := after.value.(map[string]any); ok {
		p.line("~", depth, label+p.literal(before)+" -> {")
		p.object(tuiPlanValue{}, after, depth+1, "+")
		p.line("", depth, "}")
	} else if next, ok := after.value.([]any); ok {
		p.line("~", depth, label+p.literal(before)+" -> [")
		for _, child := range next {
			p.value("", tuiPlanValue{}, tuiPlanValue{child, true}, depth+1, "+")
		}
		p.line("", depth, "]")
	} else {
		p.line("~", depth, label+tuiBad.Render(p.literal(before))+" -> "+tuiGood.Render(p.literal(after)))
	}
}

func (p *tuiPlanRenderer) list(before, after []any, depth int) {
	prefix, suffix := 0, 0
	for prefix < min(len(before), len(after)) && reflect.DeepEqual(before[prefix], after[prefix]) {
		prefix++
	}
	for suffix < min(len(before), len(after))-prefix && reflect.DeepEqual(before[len(before)-1-suffix], after[len(after)-1-suffix]) {
		suffix++
	}
	if prefix > 0 {
		p.line("", depth, fmt.Sprintf("# (%d unchanged elements hidden)", prefix))
	}
	left, right := before[prefix:len(before)-suffix], after[prefix:len(after)-suffix]
	for i := 0; i < max(len(left), len(right)); i++ {
		switch {
		case i >= len(left):
			p.value("", tuiPlanValue{}, tuiPlanValue{right[i], true}, depth, "+")
		case i >= len(right):
			p.value("", tuiPlanValue{}, tuiPlanValue{left[i], true}, depth, "-")
		case reflect.DeepEqual(left[i], right[i]):
			p.line("", depth, "# (1 unchanged element hidden)")
		default:
			p.value("", tuiPlanValue{left[i], true}, tuiPlanValue{right[i], true}, depth, "")
		}
	}
	if suffix > 0 {
		p.line("", depth, fmt.Sprintf("# (%d unchanged elements hidden)", suffix))
	}
}

func (p *tuiPlanRenderer) multiline(label, before, after string, depth int, operation string) {
	marker := operation
	if marker == "" {
		marker = "~"
	}
	old, next := strings.Split(before, "\n"), strings.Split(after, "\n")
	delimiter := "EOT"
	for strings.Contains("\n"+before+"\n"+after+"\n", "\n"+delimiter+"\n") {
		delimiter += "_"
	}
	p.line(marker, depth, label+"<<-"+delimiter)
	if operation != "" {
		for _, line := range next {
			p.line(operation, depth+1, p.ui.safe(line))
		}
	} else {
		prefix, suffix := 0, 0
		for prefix < min(len(old), len(next)) && old[prefix] == next[prefix] {
			prefix++
		}
		for suffix < min(len(old), len(next))-prefix && old[len(old)-1-suffix] == next[len(next)-1-suffix] {
			suffix++
		}
		if prefix > 0 {
			p.line("", depth+1, fmt.Sprintf("# (%d unchanged lines hidden)", prefix))
		}
		for _, line := range old[prefix : len(old)-suffix] {
			p.line("-", depth+1, p.ui.safe(line))
		}
		for _, line := range next[prefix : len(next)-suffix] {
			p.line("+", depth+1, p.ui.safe(line))
		}
		if suffix > 0 {
			p.line("", depth+1, fmt.Sprintf("# (%d unchanged lines hidden)", suffix))
		}
	}
	p.line("", depth, delimiter)
}

func tuiPlanResource(address string) string {
	var parts []string
	start, brackets := 0, 0
	quoted, escaped := false, false
	for i, char := range address {
		if escaped {
			escaped = false
			continue
		}
		if quoted && char == '\\' {
			escaped = true
			continue
		}
		if brackets > 0 && char == '"' {
			quoted = !quoted
			continue
		}
		if quoted {
			continue
		}
		switch char {
		case '[':
			brackets++
		case ']':
			brackets--
		case '.':
			if brackets == 0 {
				parts = append(parts, address[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, address[start:])
	index := 0
	for index+1 < len(parts) && parts[index] == "module" {
		index += 2
	}
	mode := "resource"
	if index < len(parts) && parts[index] == "data" {
		mode = "data"
		index++
	}
	if len(parts)-index != 2 || brackets != 0 || quoted {
		return strconv.Quote(address)
	}
	kind, name := parts[index], strings.SplitN(parts[index+1], "[", 2)[0]
	return mode + " " + strconv.Quote(kind) + " " + strconv.Quote(name)
}
