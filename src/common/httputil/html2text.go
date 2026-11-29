package httputil

import (
	"html"
	"strconv"
	"strings"

	nethtml "golang.org/x/net/html"
)

// HTML2TextConverter converts server-rendered HTML into readable terminal text.
func HTML2TextConverter(source string, width int) string {
	if width < 20 {
		width = 80
	}
	doc, err := nethtml.Parse(strings.NewReader(source))
	if err != nil {
		return strings.TrimSpace(html.UnescapeString(stripTags(source)))
	}
	var out strings.Builder
	convertNode(&out, doc, width)
	return strings.TrimSpace(collapseBlankLines(out.String())) + "\n"
}

// WithoutScripts returns server-rendered HTML with all executable script nodes removed.
func WithoutScripts(source string) string {
	doc, err := nethtml.Parse(strings.NewReader(source))
	if err != nil {
		return source
	}
	var remove func(*nethtml.Node)
	remove = func(parent *nethtml.Node) {
		for child := parent.FirstChild; child != nil; {
			next := child.NextSibling
			if child.Type == nethtml.ElementNode && child.Data == "script" {
				parent.RemoveChild(child)
			} else {
				remove(child)
			}
			child = next
		}
	}
	remove(doc)
	var output strings.Builder
	if err := nethtml.Render(&output, doc); err != nil {
		return source
	}
	return output.String()
}

func convertNode(out *strings.Builder, node *nethtml.Node, width int) {
	if node.Type == nethtml.ElementNode {
		switch node.Data {
		case "script", "style", "form", "button", "input", "select", "textarea", "noscript":
			return
		case "h1":
			text := strings.TrimSpace(textContent(node))
			if text != "" {
				out.WriteString(strings.Repeat("═", width) + "\n" + centerText(strings.ToUpper(text), width) + "\n" + strings.Repeat("═", width) + "\n\n")
			}
			return
		case "h2", "h3":
			text := strings.TrimSpace(textContent(node))
			if text != "" {
				if node.Data == "h2" {
					out.WriteString("─── " + text + " ───\n\n")
				} else {
					out.WriteString("► " + text + "\n\n")
				}
			}
			return
		case "p":
			text := strings.TrimSpace(inlineContent(node, width))
			if text != "" {
				out.WriteString(wordWrap(text, width) + "\n\n")
			}
			return
		case "ul", "ol":
			convertList(out, node, width, node.Data == "ol")
			return
		case "blockquote":
			for _, line := range strings.Split(textContent(node), "\n") {
				out.WriteString("│ " + strings.TrimSpace(line) + "\n")
			}
			out.WriteByte('\n')
			return
		case "table":
			convertTable(out, node)
			return
		case "pre":
			for _, line := range strings.Split(textContent(node), "\n") {
				out.WriteString("    " + line + "\n")
			}
			out.WriteByte('\n')
			return
		case "strong", "b":
			out.WriteString("*" + textContent(node) + "*")
			return
		case "em", "i":
			out.WriteString("_" + textContent(node) + "_")
			return
		case "code":
			out.WriteString("`" + textContent(node) + "`")
			return
		case "section", "article", "main", "header", "footer", "tr":
			before := out.Len()
			for child := node.FirstChild; child != nil; child = child.NextSibling {
				convertNode(out, child, width)
			}
			if out.Len() > before {
				out.WriteString("\n\n")
			}
			return
		case "br":
			out.WriteByte('\n')
			return
		case "hr":
			out.WriteString(strings.Repeat("─", width) + "\n\n")
			return
		case "a":
			label := strings.TrimSpace(textContent(node))
			href := attribute(node, "href")
			if label != "" {
				out.WriteString(label)
				if href != "" && href != label {
					out.WriteString(" [" + href + "]")
				}
			}
			return
		}
	}
	if node.Type == nethtml.TextNode {
		raw := html.UnescapeString(node.Data)
		text := strings.Join(strings.Fields(raw), " ")
		if text != "" {
			leadingSpace := len(raw) > 0 && (raw[0] == ' ' || raw[0] == '\n' || raw[0] == '\r' || raw[0] == '\t')
			if leadingSpace && out.Len() > 0 && !strings.HasSuffix(out.String(), "\n") && !strings.HasSuffix(out.String(), " ") {
				out.WriteByte(' ')
			}
			out.WriteString(text)
			trailingSpace := len(raw) > 0 && (raw[len(raw)-1] == ' ' || raw[len(raw)-1] == '\n' || raw[len(raw)-1] == '\r' || raw[len(raw)-1] == '\t')
			if trailingSpace && !strings.HasSuffix(out.String(), " ") {
				out.WriteByte(' ')
			}
		}
		return
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		convertNode(out, child, width)
	}
}

func inlineContent(node *nethtml.Node, width int) string {
	var out strings.Builder
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		convertNode(&out, child, width)
	}
	return strings.Join(strings.Fields(out.String()), " ")
}

func textContent(node *nethtml.Node) string {
	var out strings.Builder
	var walk func(*nethtml.Node)
	walk = func(current *nethtml.Node) {
		if current.Type == nethtml.TextNode {
			out.WriteString(current.Data)
			return
		}
		for child := current.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(node)
	return strings.Join(strings.Fields(html.UnescapeString(out.String())), " ")
}

func attribute(node *nethtml.Node, name string) string {
	for _, attr := range node.Attr {
		if attr.Key == name {
			return attr.Val
		}
	}
	return ""
}

func centerText(value string, width int) string {
	length := len([]rune(value))
	if length >= width {
		return value
	}
	padding := (width - length) / 2
	return strings.Repeat(" ", padding) + value
}

func wordWrap(value string, width int) string {
	if width < 1 {
		width = 80
	}
	words := strings.Fields(value)
	var lines []string
	line := ""
	for _, word := range words {
		if line != "" && len([]rune(line))+1+len([]rune(word)) > width {
			lines = append(lines, line)
			line = ""
		}
		if line != "" {
			line += " "
		}
		line += word
	}
	if line != "" {
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

func convertList(out *strings.Builder, node *nethtml.Node, width int, ordered bool) {
	index := 0
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if child.Type != nethtml.ElementNode || child.Data != "li" {
			continue
		}
		index++
		prefix := "• "
		if ordered {
			prefix = strconv.Itoa(index) + ". "
		}
		wrapped := strings.Split(wordWrap(textContent(child), max(1, width-len([]rune(prefix)))), "\n")
		for lineIndex, line := range wrapped {
			if lineIndex == 0 {
				out.WriteString("  " + prefix + line + "\n")
			} else {
				out.WriteString("    " + line + "\n")
			}
		}
	}
	out.WriteByte('\n')
}

func convertTable(out *strings.Builder, table *nethtml.Node) {
	var rows [][]string
	var visit func(*nethtml.Node)
	visit = func(node *nethtml.Node) {
		if node.Type == nethtml.ElementNode && node.Data == "tr" {
			var cells []string
			for cell := node.FirstChild; cell != nil; cell = cell.NextSibling {
				if cell.Type == nethtml.ElementNode && (cell.Data == "th" || cell.Data == "td") {
					cells = append(cells, strings.TrimSpace(textContent(cell)))
				}
			}
			if len(cells) > 0 {
				rows = append(rows, cells)
			}
			return
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			visit(child)
		}
	}
	visit(table)
	if len(rows) == 0 {
		return
	}
	columns := 0
	for _, row := range rows {
		columns = max(columns, len(row))
	}
	widths := make([]int, columns)
	for _, row := range rows {
		for index, cell := range row {
			widths[index] = min(40, max(widths[index], len([]rune(cell))))
		}
	}
	separator := func(left, middle, right string) {
		out.WriteString(left)
		for index, width := range widths {
			out.WriteString(strings.Repeat("─", width+2))
			if index < len(widths)-1 {
				out.WriteString(middle)
			}
		}
		out.WriteString(right + "\n")
	}
	separator("┌", "┬", "┐")
	for rowIndex, row := range rows {
		out.WriteString("│")
		for index := range widths {
			cell := ""
			if index < len(row) {
				cell = row[index]
			}
			if len([]rune(cell)) > widths[index] {
				cell = string([]rune(cell)[:widths[index]-1]) + "…"
			}
			out.WriteString(" " + cell + strings.Repeat(" ", widths[index]-len([]rune(cell))+1) + "│")
		}
		out.WriteByte('\n')
		if rowIndex == 0 {
			separator("├", "┼", "┤")
		}
	}
	separator("└", "┴", "┘")
	out.WriteByte('\n')
}

func collapseBlankLines(value string) string {
	lines := strings.Split(value, "\n")
	out := make([]string, 0, len(lines))
	blank := false
	for _, line := range lines {
		isBlank := strings.TrimSpace(line) == ""
		if isBlank && blank {
			continue
		}
		out = append(out, strings.TrimRight(line, " \t\r"))
		blank = isBlank
	}
	return strings.Join(out, "\n")
}

func stripTags(value string) string {
	var out strings.Builder
	inside := false
	for _, r := range value {
		switch r {
		case '<':
			inside = true
		case '>':
			inside = false
		default:
			if !inside {
				out.WriteRune(r)
			}
		}
	}
	return html.UnescapeString(out.String())
}
