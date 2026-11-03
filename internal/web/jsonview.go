package web

import (
	"encoding/json"
	"fmt"
	"html"
	"html/template"
	"io"
	"strconv"
	"strings"

	"dioskuri/internal/report"
)

// jsonNode is a parsed JSON value that keeps object key order.
type jsonNode struct {
	key      string
	kind     byte // '{', '[', 's' string, 'n' number, 'b' bool or null
	scalar   string
	children []*jsonNode
}

func parseJSON(dec *json.Decoder) (*jsonNode, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		n := &jsonNode{kind: byte(t)}
		for dec.More() {
			var key string
			if t == '{' {
				k, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, _ = k.(string)
			}
			child, err := parseJSON(dec)
			if err != nil {
				return nil, err
			}
			child.key = key
			n.children = append(n.children, child)
		}
		if _, err := dec.Token(); err != nil { // closing delimiter
			return nil, err
		}
		return n, nil
	case string:
		return &jsonNode{kind: 's', scalar: t}, nil
	case json.Number:
		return &jsonNode{kind: 'n', scalar: t.String()}, nil
	case bool:
		return &jsonNode{kind: 'b', scalar: strconv.FormatBool(t)}, nil
	case nil:
		return &jsonNode{kind: 'b', scalar: "null"}, nil
	}
	return nil, fmt.Errorf("unexpected token %v", tok)
}

// jsonTree renders a JSON document as nested, collapsible HTML. It reports
// false if raw is not a single JSON object or array.
func jsonTree(raw string) (template.HTML, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || (raw[0] != '{' && raw[0] != '[') {
		return "", false
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	root, err := parseJSON(dec)
	if err != nil {
		return "", false
	}
	if _, err := dec.Token(); err != io.EOF {
		return "", false
	}
	var b strings.Builder
	b.WriteString(`<div class="json">`)
	writeNode(&b, root, 0)
	b.WriteString(`</div>`)
	return template.HTML(b.String()), true
}

// byteKeys are restic fields holding byte counts; they get a readable size.
func isByteKey(key string) bool {
	return strings.Contains(key, "bytes") || strings.HasPrefix(key, "data_added") || strings.HasSuffix(key, "_size")
}

func writeNode(b *strings.Builder, n *jsonNode, depth int) {
	label := ""
	if n.key != "" {
		label = `<span class="j-key">` + html.EscapeString(n.key) + `</span>: `
	}
	switch n.kind {
	case '{', '[':
		open, close := "{", "}"
		if n.kind == '[' {
			open, close = "[", "]"
		}
		if len(n.children) == 0 {
			fmt.Fprintf(b, `<div class="j-row">%s<span class="j-punct">%s%s</span></div>`, label, open, close)
			return
		}
		attr := ""
		if depth < 2 {
			attr = " open"
		}
		unit := "keys"
		if n.kind == '[' {
			unit = "items"
		}
		fmt.Fprintf(b, `<details class="j-node"%s><summary>%s<span class="j-punct">%s</span> <span class="j-count">%d %s</span></summary><div class="j-children">`,
			attr, label, open, len(n.children), unit)
		for _, c := range n.children {
			writeNode(b, c, depth+1)
		}
		fmt.Fprintf(b, `</div><span class="j-punct">%s</span></details>`, close)
	case 's':
		fmt.Fprintf(b, `<div class="j-row">%s<span class="j-str">"%s"</span></div>`, label, html.EscapeString(n.scalar))
	case 'n':
		hint := ""
		if v, err := strconv.ParseInt(n.scalar, 10, 64); err == nil && isByteKey(n.key) && v >= 1024 {
			hint = ` <span class="j-hint">` + html.EscapeString(report.Bytes(v)) + `</span>`
		}
		fmt.Fprintf(b, `<div class="j-row">%s<span class="j-num">%s</span>%s</div>`, label, html.EscapeString(n.scalar), hint)
	default:
		fmt.Fprintf(b, `<div class="j-row">%s<span class="j-lit">%s</span></div>`, label, html.EscapeString(n.scalar))
	}
}

// outputLine is one line of command output: a JSON tree or plain text.
type outputLine struct {
	JSON template.HTML
	Text string
}

// maxOutputLines limits what the call page renders; the raw view has all.
const maxOutputLines = 2000

// outputLines splits output into lines and renders JSON lines as trees.
func outputLines(s string) (lines []outputLine, total int) {
	all := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if s == "" {
		return nil, 0
	}
	for i, l := range all {
		if i == maxOutputLines {
			break
		}
		if tree, ok := jsonTree(l); ok {
			lines = append(lines, outputLine{JSON: tree})
		} else {
			lines = append(lines, outputLine{Text: l})
		}
	}
	return lines, len(all)
}
