package web

import (
	"fmt"
	"strings"

	"golang.org/x/net/html"
)

// stripTags lists elements removed entirely before Markdown/text rendering.
var stripTags = map[string]bool{
	"script": true, "style": true, "noscript": true, "svg": true,
	"nav": true, "footer": true, "aside": true, "head": true, "title": true,
}

// parseHTML parses raw HTML into a node tree.
func parseHTML(raw string) (*html.Node, error) {
	return html.Parse(strings.NewReader(raw))
}

// extractTitle returns the text of the document's <title> element, if any.
func extractTitle(doc *html.Node) string {
	var title string
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if title != "" {
			return
		}
		if n.Type == html.ElementNode && strings.EqualFold(n.Data, "title") {
			title = strings.TrimSpace(textContent(n))
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return title
}

// contentRoot picks the subtree to render: <main> or <article> when present and
// non-trivial, otherwise <body> (or the document itself).
func contentRoot(doc *html.Node) *html.Node {
	body := findFirst(doc, "body")
	if body == nil {
		body = doc
	}
	if main := findFirst(doc, "main"); main != nil && nonTrivial(main) {
		return main
	}
	if article := findFirst(doc, "article"); article != nil && nonTrivial(article) {
		return article
	}
	return body
}

func findFirst(n *html.Node, tag string) *html.Node {
	if n.Type == html.ElementNode && strings.EqualFold(n.Data, tag) {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if found := findFirst(c, tag); found != nil {
			return found
		}
	}
	return nil
}

// nonTrivial reports whether the subtree holds at least a little readable text.
func nonTrivial(n *html.Node) bool {
	return len([]rune(strings.TrimSpace(textContent(n)))) >= 20
}

// textContent concatenates all descendant text nodes.
func textContent(n *html.Node) string {
	var sb strings.Builder
	var walk func(*html.Node)
	walk = func(x *html.Node) {
		if x.Type == html.TextNode {
			sb.WriteString(x.Data)
		}
		for c := x.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return sb.String()
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

// renderText extracts clean plain text from a node tree.
func renderText(root *html.Node) string {
	var sb strings.Builder
	renderTextNode(root, &sb)
	return normalizeText(sb.String())
}

func renderTextNode(n *html.Node, sb *strings.Builder) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		switch c.Type {
		case html.TextNode:
			sb.WriteString(c.Data)
		case html.ElementNode:
			tag := strings.ToLower(c.Data)
			if stripTags[tag] {
				continue
			}
			switch tag {
			case "br":
				sb.WriteString("\n")
			case "p", "div", "section", "article", "main", "header",
				"h1", "h2", "h3", "h4", "h5", "h6", "li", "tr", "blockquote",
				"pre", "table", "ul", "ol", "figure", "figcaption", "hr":
				sb.WriteString("\n")
				renderTextNode(c, sb)
				sb.WriteString("\n")
			case "td", "th":
				renderTextNode(c, sb)
				sb.WriteString("\t")
			default:
				renderTextNode(c, sb)
			}
		}
	}
}

// renderMarkdown renders a node tree as clean, readable Markdown.
func renderMarkdown(root *html.Node) string {
	var sb strings.Builder
	renderMarkdownNode(root, &sb)
	return normalizeMarkdown(sb.String())
}

func renderMarkdownNode(n *html.Node, sb *strings.Builder) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		switch c.Type {
		case html.TextNode:
			sb.WriteString(c.Data)
		case html.CommentNode, html.DoctypeNode:
			// skip
		case html.ElementNode:
			renderMarkdownElement(c, sb)
		}
	}
}

func renderMarkdownElement(n *html.Node, sb *strings.Builder) {
	tag := strings.ToLower(n.Data)
	if stripTags[tag] {
		return
	}
	switch tag {
	case "h1", "h2", "h3", "h4", "h5", "h6":
		level := int(tag[1] - '0')
		sb.WriteString("\n\n")
		sb.WriteString(strings.Repeat("#", level))
		sb.WriteString(" ")
		sb.WriteString(inlineMarkdown(n))
		sb.WriteString("\n\n")
	case "p":
		sb.WriteString("\n\n")
		renderMarkdownNode(n, sb)
		sb.WriteString("\n\n")
	case "br":
		sb.WriteString("\n")
	case "hr":
		sb.WriteString("\n\n---\n\n")
	case "a":
		href := strings.TrimSpace(attr(n, "href"))
		label := inlineMarkdown(n)
		switch {
		case label == "":
			sb.WriteString(href)
		case href == "" || href == label:
			sb.WriteString(label)
		default:
			sb.WriteString("[" + label + "](" + href + ")")
		}
	case "code":
		sb.WriteString("`" + strings.TrimSpace(textContent(n)) + "`")
	case "pre":
		sb.WriteString("\n\n```\n")
		sb.WriteString(strings.Trim(textContent(n), "\n"))
		sb.WriteString("\n```\n\n")
	case "strong", "b":
		sb.WriteString("**" + inlineMarkdown(n) + "**")
	case "em", "i":
		sb.WriteString("*" + inlineMarkdown(n) + "*")
	case "ul", "ol":
		renderList(n, sb)
	case "blockquote":
		renderBlockquote(n, sb)
	case "table":
		renderTable(n, sb)
	case "div", "section", "article", "main", "header", "figure", "figcaption":
		sb.WriteString("\n\n")
		renderMarkdownNode(n, sb)
		sb.WriteString("\n\n")
	default:
		renderMarkdownNode(n, sb)
	}
}

// inlineMarkdown renders inline content (text and phrasing elements) only,
// skipping block-level elements.
func inlineMarkdown(n *html.Node) string {
	var sb strings.Builder
	renderInlineMarkdown(n, &sb)
	return collapseWhitespace(sb.String())
}

func renderInlineMarkdown(n *html.Node, sb *strings.Builder) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		switch c.Type {
		case html.TextNode:
			sb.WriteString(c.Data)
		case html.ElementNode:
			tag := strings.ToLower(c.Data)
			if stripTags[tag] || isBlockTag(tag) {
				continue
			}
			switch tag {
			case "a":
				href := strings.TrimSpace(attr(c, "href"))
				label := collapseWhitespace(textContent(c))
				if href != "" && label != "" && href != label {
					sb.WriteString("[" + label + "](" + href + ")")
				} else if label != "" {
					sb.WriteString(label)
				} else {
					sb.WriteString(href)
				}
			case "code":
				sb.WriteString("`" + strings.TrimSpace(textContent(c)) + "`")
			case "strong", "b":
				sb.WriteString("**" + inlineMarkdown(c) + "**")
			case "em", "i":
				sb.WriteString("*" + inlineMarkdown(c) + "*")
			case "br":
				sb.WriteString(" ")
			default:
				renderInlineMarkdown(c, sb)
			}
		}
	}
}

func isBlockTag(tag string) bool {
	switch tag {
	case "p", "div", "section", "article", "main", "header",
		"h1", "h2", "h3", "h4", "h5", "h6", "ul", "ol", "li", "table", "tr",
		"td", "th", "blockquote", "pre", "figure", "figcaption", "hr":
		return true
	}
	return false
}

func renderList(n *html.Node, sb *strings.Builder) {
	ordered := strings.ToLower(n.Data) == "ol"
	sb.WriteString("\n\n")
	idx := 1
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode || strings.ToLower(c.Data) != "li" {
			continue
		}
		if ordered {
			fmt.Fprintf(sb, "%d. ", idx)
			idx++
		} else {
			sb.WriteString("- ")
		}
		sb.WriteString(inlineMarkdown(c))
		for d := c.FirstChild; d != nil; d = d.NextSibling {
			if d.Type == html.ElementNode {
				dt := strings.ToLower(d.Data)
				if dt == "ul" || dt == "ol" {
					sb.WriteString("\n")
					renderList(d, sb)
				}
			}
		}
		sb.WriteString("\n")
	}
	sb.WriteString("\n\n")
}

func renderBlockquote(n *html.Node, sb *strings.Builder) {
	var inner strings.Builder
	renderMarkdownNode(n, &inner)
	text := normalizeMarkdown(inner.String())
	sb.WriteString("\n\n")
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) == "" {
			sb.WriteString(">\n")
		} else {
			sb.WriteString("> " + line + "\n")
		}
	}
	sb.WriteString("\n\n")
}

func renderTable(n *html.Node, sb *strings.Builder) {
	var rows [][]string
	collectRows(n, &rows)
	if len(rows) == 0 {
		return
	}
	maxCols := 0
	for _, r := range rows {
		if len(r) > maxCols {
			maxCols = len(r)
		}
	}
	sb.WriteString("\n\n")
	for i, r := range rows {
		sb.WriteString("| ")
		sb.WriteString(strings.Join(r, " | "))
		sb.WriteString(" |\n")
		if i == 0 {
			seps := make([]string, maxCols)
			for j := range seps {
				seps[j] = "---"
			}
			sb.WriteString("| " + strings.Join(seps, " | ") + " |\n")
		}
	}
	sb.WriteString("\n")
}

func collectRows(n *html.Node, rows *[][]string) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode {
			continue
		}
		if strings.ToLower(c.Data) == "tr" {
			*rows = append(*rows, collectCells(c))
		} else {
			collectRows(c, rows)
		}
	}
}

func collectCells(tr *html.Node) []string {
	var cells []string
	for c := tr.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode {
			continue
		}
		tag := strings.ToLower(c.Data)
		if tag == "td" || tag == "th" {
			cells = append(cells, collapseWhitespace(inlineMarkdown(c)))
		}
	}
	return cells
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// normalizeText produces clean plain text with collapsed blank lines.
func normalizeText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = strings.Join(strings.Fields(line), " ")
	}
	return strings.TrimSpace(collapseNewlines(strings.Join(lines, "\n")))
}

// normalizeMarkdown collapses blank lines and cleans whitespace while leaving
// fenced code blocks intact.
func normalizeMarkdown(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	inCode := false
	for i, line := range lines {
		line = strings.TrimRight(line, " \t")
		if strings.HasPrefix(strings.TrimLeft(line, " "), "```") {
			inCode = !inCode
			lines[i] = line
			continue
		}
		if !inCode {
			lines[i] = strings.Join(strings.Fields(line), " ")
		} else {
			lines[i] = line
		}
	}
	return strings.TrimSpace(collapseNewlines(strings.Join(lines, "\n")))
}

// collapseNewlines reduces runs of three or more newlines to at most two.
func collapseNewlines(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	run := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			run++
			if run <= 2 {
				sb.WriteByte('\n')
			}
		} else {
			run = 0
			sb.WriteByte(s[i])
		}
	}
	return sb.String()
}
