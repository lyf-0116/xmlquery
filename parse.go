package xmlquery

import (
	"bufio"
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"

	"github.com/antchfx/xpath"
	"golang.org/x/net/html/charset"
)

var xmlMIMERegex = regexp.MustCompile(`(?i)((application|image|message|model)/((\w|\.|-)+\+?)?|text/)(wb)?xml`)

// LoadURL loads the XML document from the specified URL.
func LoadURL(url string) (*Node, error) {
	resp, err := http.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// Make sure the Content-Type has a valid XML MIME type
	if xmlMIMERegex.MatchString(resp.Header.Get("Content-Type")) {
		return Parse(resp.Body)
	}
	return nil, fmt.Errorf("invalid XML document(%s)", resp.Header.Get("Content-Type"))
}

// Parse returns the parse tree for the XML from the given Reader.
func Parse(r io.Reader) (*Node, error) {
	return ParseWithOptions(r, ParserOptions{})
}

// ParseWithOptions is like parse, but with custom options
func ParseWithOptions(r io.Reader, options ParserOptions) (*Node, error) {
	var lineStarts []int
	// If line numbers are requested, read all data for position tracking
	if options.WithLineNumbers {
		var err error
		var data []byte
		data, err = io.ReadAll(r)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(data)

		// Pre-calculate line starts
		lineStarts = []int{0}
		for i, b := range data {
			if b == '\n' {
				lineStarts = append(lineStarts, i+1)
			}
		}
	}

	p := createParser(r)
	if options.WithLineNumbers {
		p.lineStarts = lineStarts
	}
	options.apply(p)

	var err error
	for err == nil {
		_, err = p.parse()
	}

	if err == io.EOF {
		// additional check for validity
		// according to: https://www.w3.org/TR/xml
		// the document MUST contain at least ONE element
		valid := false
		for doc := p.doc; doc != nil; doc = doc.NextSibling {
			for node := doc.FirstChild; node != nil; node = node.NextSibling {
				if node.Type == ElementNode {
					valid = true
					break
				}
			}
		}
		if !valid {
			return nil, fmt.Errorf("xmlquery: invalid XML document")
		}

		return p.doc, nil
	}

	return nil, err
}

type parser struct {
	decoder             *xml.Decoder
	doc                 *Node
	level               int
	prev                *Node
	streamElementXPath  *xpath.Expr   // Under streaming mode, this specifies the xpath to the target element node(s).
	streamElementFilter *xpath.Expr   // If specified, it provides further filtering on the target element.
	streamNode          *Node         // Need to remember the last target node So we can clean it up upon next Read() call.
	streamNodePrev      *Node         // Need to remember target node's prev so upon target node removal, we can restore correct prev.
	reader              *cachedReader // Need to maintain a reference to the reader, so we can determine whether a node contains CDATA.
	// prefix2space is the active prefix -> namespace URI bindings. The xml
	// prefix is always bound per the XML specification.
	prefix2space map[string]string
	// space2prefix holds the active URI -> prefix bindings. A URI may be bound
	// to several prefixes; every binding is registered here so the original
	// prefix can be recovered when serializing elements and attributes.
	space2prefix map[string][]string
	// prefixFrames records, per element depth, the prefix bindings shadowed by
	// that element so they can be restored when leaving its subtree.
	prefixFrames []*namespaceFrame
	lineStarts   []int
}

// namespaceFrame remembers the prefix bindings that were active before an
// element pushed its own xmlns declarations. Each entry stores the previous
// URI of a rebound prefix; an empty URI means the prefix was previously
// undeclared and has to be removed again.
type namespaceFrame struct {
	prefixes map[string]string
}

func createParser(r io.Reader) *parser {
	reader := newCachedReader(bufio.NewReader(r))
	p := &parser{
		decoder:      xml.NewDecoder(reader),
		doc:          &Node{Type: DocumentNode},
		level:        0,
		reader:       reader,
		prefix2space: map[string]string{"xml": "http://www.w3.org/XML/1998/namespace"},
		space2prefix: map[string][]string{"http://www.w3.org/XML/1998/namespace": {"xml"}},
		lineStarts:   nil,
	}
	if p.decoder.CharsetReader == nil {
		p.decoder.CharsetReader = charset.NewReaderLabel
	}
	p.prev = p.doc
	return p
}

// lineNumberAtOffset returns the 1-based source line at the start of a token.
func (p *parser) lineNumberAtOffset(offset int64) int {
	if len(p.lineStarts) == 0 {
		return 0
	}
	return sort.Search(len(p.lineStarts), func(i int) bool {
		return int64(p.lineStarts[i]) > offset
	})
}

// pushNamespaceFrame opens a new scope and registers the xmlns declarations
// carried by a start element. Declarations stay active until the matching end
// element calls popNamespaceFrame.
func (p *parser) pushNamespaceFrame(attr []xml.Attr) {
	frame := &namespaceFrame{prefixes: make(map[string]string)}
	for _, att := range attr {
		switch att.Name.Space {
		case "xmlns":
			// Prefixed namespace declaration: xmlns:prefix="...".
			frame.prefixes[att.Name.Local] = p.prefix2space[att.Name.Local]
			p.bindPrefix(att.Name.Local, att.Value)
		case "":
			// Default namespace declaration only when it is the bare
			// xmlns="..."; an attribute such as p:xmlns lives in Space "p".
			if att.Name.Local != "xmlns" {
				continue
			}
			// Default namespace declaration: xmlns="...". It binds the
			// empty prefix.
			frame.prefixes[""] = p.prefix2space[""]
			p.bindPrefix("", att.Value)
		}
	}
	p.prefixFrames = append(p.prefixFrames, frame)
}

// popNamespaceFrame restores every prefix binding shadowed by the element
// whose scope is being closed.
func (p *parser) popNamespaceFrame() {
	last := len(p.prefixFrames) - 1
	if last < 0 {
		return
	}
	frame := p.prefixFrames[last]
	for prefix, previous := range frame.prefixes {
		if current := p.prefix2space[prefix]; current != "" {
			p.removeSpacePrefix(current, prefix)
		}
		if previous == "" {
			delete(p.prefix2space, prefix)
		} else {
			p.bindPrefix(prefix, previous)
		}
	}
	p.prefixFrames[last] = nil
	p.prefixFrames = p.prefixFrames[:last]
}

// bindPrefix adds a prefix -> URI binding and registers the prefix on the
// URI's candidate list, without duplicating entries.
func (p *parser) bindPrefix(prefix, space string) {
	p.prefix2space[prefix] = space
	if prefix == "" {
		// The default namespace must not be offered as a serialization
		// prefix: elements in it keep an empty Prefix and rely on xmlns="...".
		return
	}
	for _, candidate := range p.space2prefix[space] {
		if candidate == prefix {
			return
		}
	}
	p.space2prefix[space] = append(p.space2prefix[space], prefix)
}

// removeSpacePrefix drops a prefix from a URI's candidate list.
func (p *parser) removeSpacePrefix(space, prefix string) {
	candidates := p.space2prefix[space]
	for i, candidate := range candidates {
		if candidate == prefix {
			p.space2prefix[space] = append(candidates[:i], candidates[i+1:]...)
			if len(p.space2prefix[space]) == 0 {
				delete(p.space2prefix, space)
			}
			return
		}
	}
}

// prefixForSpace resolves the prefix bound to a namespace URI. When several
// prefixes share the same URI, markerIndex points at the colon preceding the
// raw source name so the prefix used by the source document is kept; an empty
// string denotes the default namespace.
func (p *parser) prefixForSpace(space string, markerIndex int) string {
	// The default namespace always wins for unprefixed source names: its
	// elements and attributes must keep an empty prefix and rely on xmlns="...".
	if defaultSpace, ok := p.prefix2space[""]; ok && defaultSpace == space {
		return ""
	}
	candidates := p.space2prefix[space]
	switch len(candidates) {
	case 0:
		return ""
	case 1:
		return candidates[0]
	}
	// Several prefixes share this URI. Probe the raw source bytes directly
	// before the given local name, instead of a substring search which would
	// also match xmlns declarations inside the same start tag. The cache holds
	// the whole start tag currently being decoded.
	cached := string(p.reader.Cache())
	if markerIndex < 1 {
		return candidates[len(candidates)-1]
	}
	prefixStart := strings.LastIndexAny(cached[:markerIndex], "< \t\r\n") + 1
	sourcePrefix := cached[prefixStart:markerIndex]
	for _, prefix := range candidates {
		if prefix == sourcePrefix {
			return prefix
		}
	}
	return candidates[len(candidates)-1]
}

// sourceMarkerIndex locates the colon preceding the given local name in the
// cached raw start tag, starting the search at from. It returns -1 when the
// name is not found or is written without a prefix.
func (p *parser) sourceMarkerIndex(local string, from int) int {
	cached := p.reader.Cache()
	if from >= len(cached) {
		return -1
	}
	marker := []byte(":" + local)
	index := bytes.Index(cached[from:], marker)
	if index < 0 {
		return -1
	}
	return from + index
}

func (p *parser) parse() (*Node, error) {
	var streamElementNodeCounter int
	for {
		p.reader.StartCaching()
		lineNumber := p.lineNumberAtOffset(p.decoder.InputOffset())
		tok, err := p.decoder.Token()
		p.reader.StopCaching()

		if err != nil {
			return nil, err
		}

		switch tok := tok.(type) {
		case xml.StartElement:
			if p.level == 0 {
				// mising XML declaration
				attributes := make([]Attr, 1)
				attributes[0].Name = xml.Name{Local: "version"}
				attributes[0].Value = "1.0"
				node := &Node{
					Type:       DeclarationNode,
					Data:       "xml",
					Attr:       attributes,
					level:      1,
					LineNumber: lineNumber,
				}
				AddChild(p.prev, node)
				p.level = 1
				p.prev = node
			}

			// Namespace aliases declared by this element apply only in its subtree.
			p.pushNamespaceFrame(tok.Attr)

			if space := tok.Name.Space; space != "" {
				_, hasNamedPrefix := p.space2prefix[space]
				defaultSpace, hasDefaultPrefix := p.prefix2space[""]
				if !hasNamedPrefix && !(hasDefaultPrefix && defaultSpace == space) && p.decoder.Strict {
					return nil, fmt.Errorf("xmlquery: invalid XML document, namespace %s is missing", space)
				}
			}

			attributes := make([]Attr, len(tok.Attr))
			// Attribute names only appear after the element name; locate the
			// first whitespace ending it so a same-named element and attribute
			// (e.g. <p:a q:a="..."/>) do not alias the same source marker.
			searchFrom := strings.IndexAny(string(p.reader.Cache()), " \t\r\n")
			if searchFrom < 0 {
				searchFrom = len(p.reader.Cache())
			}
			for i, att := range tok.Attr {
				name := att.Name
				// xmlns declarations are not in a namespace scope: their
				// "xmlns" marker must be preserved so the attribute axis can
				// filter them while SelectAttr and serialization keep working.
				// A prefixed attribute such as p:xmlns is a regular attribute.
				if att.Name.Space != "xmlns" && !(att.Name.Space == "" && att.Name.Local == "xmlns") {
					markerIndex := p.sourceMarkerIndex(att.Name.Local, searchFrom)
					if markerIndex >= 0 {
						searchFrom = markerIndex + len(att.Name.Local) + 1
					}
					name.Space = p.prefixForSpace(att.Name.Space, markerIndex)
				}
				attributes[i] = Attr{
					Name:         name,
					Value:        att.Value,
					NamespaceURI: att.Name.Space,
				}
			}

			node := &Node{
				Type:         ElementNode,
				Data:         tok.Name.Local,
				NamespaceURI: tok.Name.Space,
				Attr:         attributes,
				level:        p.level,
				LineNumber:   lineNumber,
			}

			if p.level == p.prev.level {
				AddSibling(p.prev, node)
			} else if p.level > p.prev.level {
				AddChild(p.prev, node)
			} else if p.level < p.prev.level {
				for i := p.prev.level - p.level; i > 1; i-- {
					p.prev = p.prev.Parent
				}
				AddSibling(p.prev.Parent, node)
			}

			if node.NamespaceURI != "" {
				node.Prefix = p.prefixForSpace(node.NamespaceURI, p.sourceMarkerIndex(node.Data, 0))
			}
			// If we're in the streaming mode, we need to remember the node if it is the target node
			// so that when we finish processing the node's EndElement, we know how/what to return to
			// caller. Also we need to remove the target node from the tree upon next Read() call so
			// memory doesn't grow unbounded.
			if p.streamElementXPath != nil {
				if p.streamNode == nil {
					if QuerySelector(p.doc, p.streamElementXPath) != nil {
						p.streamNode = node
						p.streamNodePrev = p.prev
						streamElementNodeCounter = 1
					}
				} else {
					streamElementNodeCounter++
				}
			}
			p.prev = node
			p.level++
		case xml.EndElement:
			p.level--
			p.popNamespaceFrame()
			// If we're in streaming mode, and we already have a potential streaming
			// target node identified (p.streamNode != nil) then we need to check if
			// this is the real one we want to return to caller.
			if p.streamNode != nil {
				streamElementNodeCounter--
				if streamElementNodeCounter == 0 {
					// Now we know this element node is the at least passing the initial
					// p.streamElementXPath check and is a potential target node candidate.
					// We need to have 1 more check with p.streamElementFilter (if given) to
					// ensure it is really the element node we want.
					// The reason we need a two-step check process is because the following
					// situation:
					//   <AAA><BBB>b1</BBB></AAA>
					// And say the p.streamElementXPath = "/AAA/BBB[. != 'b1']". Now during
					// xml.StartElement time, the <BBB> node is still empty, so it will pass
					// the p.streamElementXPath check. However, eventually we know this <BBB>
					// shouldn't be returned to the caller. Having a second more fine-grained
					// filter check ensures that. So in this case, the caller should really
					// setup the stream parser with:
					//   streamElementXPath = "/AAA/BBB["
					//   streamElementFilter = "/AAA/BBB[. != 'b1']"
					if p.streamElementFilter == nil || QuerySelector(p.doc, p.streamElementFilter) != nil {
						return p.streamNode, nil
					}
					// otherwise, this isn't our target node, clean things up.
					// note we also remove the underlying *Node from the node tree, to prevent
					// future stream node candidate selection error.
					RemoveFromTree(p.streamNode)
					p.prev = p.streamNodePrev
					p.streamNode = nil
					p.streamNodePrev = nil
				}
			}
		case xml.CharData:
			// First, normalize the cache...
			cached := bytes.ToUpper(p.reader.CacheWithLimit(9))
			nodeType := TextNode
			if bytes.HasPrefix(cached, []byte("<![CDATA[")) || bytes.HasPrefix(cached, []byte("![CDATA[")) {
				nodeType = CharDataNode
			}
			node := &Node{Type: nodeType, Data: string(tok), level: p.level, LineNumber: lineNumber}
			if p.level == p.prev.level {
				AddSibling(p.prev, node)
			} else if p.level > p.prev.level {
				AddChild(p.prev, node)
			} else if p.level < p.prev.level {
				for i := p.prev.level - p.level; i > 1; i-- {
					p.prev = p.prev.Parent
				}
				AddSibling(p.prev.Parent, node)
			}
		case xml.Comment:
			node := &Node{Type: CommentNode, Data: string(tok), level: p.level, LineNumber: lineNumber}
			if p.level == p.prev.level {
				AddSibling(p.prev, node)
			} else if p.level > p.prev.level {
				AddChild(p.prev, node)
			} else if p.level < p.prev.level {
				for i := p.prev.level - p.level; i > 1; i-- {
					p.prev = p.prev.Parent
				}
				AddSibling(p.prev.Parent, node)
			}
		case xml.ProcInst: // Processing Instruction
			level := p.level
			if p.prev.Type == DocumentNode {
				level = p.level + 1
			}
			node := &Node{Type: DeclarationNode, Data: tok.Target, level: level, LineNumber: lineNumber}
			pairs := strings.Split(string(tok.Inst), " ")
			for _, pair := range pairs {
				pair = strings.TrimSpace(pair)
				if i := strings.Index(pair, "="); i > 0 {
					AddAttr(node, pair[:i], strings.Trim(pair[i+1:], `"'`))
				}
			}
			if tok.Target != "xml" {
				node.Type = ProcessingInstruction
				node.ProcInst = &ProcInstData{Target: tok.Target, Inst: strings.TrimSpace(string(tok.Inst))}
			}
			if level == p.prev.level {
				AddSibling(p.prev, node)
			} else if level > p.prev.level {
				AddChild(p.prev, node)
			} else if level < p.prev.level {
				for i := p.prev.level - level; i > 1; i-- {
					p.prev = p.prev.Parent
				}
				AddSibling(p.prev.Parent, node)
			}
			p.prev = node
			p.level = level
		case xml.Directive:
			node := &Node{Type: NotationNode, Data: string(tok), level: p.level, LineNumber: lineNumber}
			if p.level == p.prev.level {
				AddSibling(p.prev, node)
			} else if p.level > p.prev.level {
				AddChild(p.prev, node)
			} else if p.level < p.prev.level {
				for i := p.prev.level - p.level; i > 1; i-- {
					p.prev = p.prev.Parent
				}
				AddSibling(p.prev.Parent, node)
			}
		}
	}
}

// StreamParser enables loading and parsing an XML document in a streaming
// fashion.
type StreamParser struct {
	p *parser
}

// CreateStreamParser creates a StreamParser. Argument streamElementXPath is
// required.
// Argument streamElementFilter is optional and should only be used in advanced
// scenarios.
//
// Scenario 1: simple case:
//
//	xml := `<AAA><BBB>b1</BBB><BBB>b2</BBB></AAA>`
//	sp, err := CreateStreamParser(strings.NewReader(xml), "/AAA/BBB")
//	if err != nil {
//	    panic(err)
//	}
//	for {
//	    n, err := sp.Read()
//	    if err != nil {
//	        break
//	    }
//	    fmt.Println(n.OutputXML(true))
//	}
//
// Output will be:
//
//	<BBB>b1</BBB>
//	<BBB>b2</BBB>
//
// Scenario 2: advanced case:
//
//	xml := `<AAA><BBB>b1</BBB><BBB>b2</BBB></AAA>`
//	sp, err := CreateStreamParser(strings.NewReader(xml), "/AAA/BBB", "/AAA/BBB[. != 'b1']")
//	if err != nil {
//	    panic(err)
//	}
//	for {
//	    n, err := sp.Read()
//	    if err != nil {
//	        break
//	    }
//	    fmt.Println(n.OutputXML(true))
//	}
//
// Output will be:
//
//	<BBB>b2</BBB>
//
// As the argument names indicate, streamElementXPath should be used for
// providing xpath query pointing to the target element node only, no extra
// filtering on the element itself or its children; while streamElementFilter,
// if needed, can provide additional filtering on the target element and its
// children.
//
// CreateStreamParser returns an error if either streamElementXPath or
// streamElementFilter, if provided, cannot be successfully parsed and compiled
// into a valid xpath query.
func CreateStreamParser(r io.Reader, streamElementXPath string, streamElementFilter ...string) (*StreamParser, error) {
	return CreateStreamParserWithOptions(r, ParserOptions{}, streamElementXPath, streamElementFilter...)
}

// CreateStreamParserWithOptions is like CreateStreamParser, but with custom options
func CreateStreamParserWithOptions(
	r io.Reader,
	options ParserOptions,
	streamElementXPath string,
	streamElementFilter ...string,
) (*StreamParser, error) {
	elemXPath, err := getQuery(streamElementXPath)
	if err != nil {
		return nil, fmt.Errorf("invalid streamElementXPath '%s', err: %s", streamElementXPath, err.Error())
	}
	elemFilter := (*xpath.Expr)(nil)
	if len(streamElementFilter) > 0 {
		elemFilter, err = getQuery(streamElementFilter[0])
		if err != nil {
			return nil, fmt.Errorf("invalid streamElementFilter '%s', err: %s", streamElementFilter[0], err.Error())
		}
	}
	parser := createParser(r)
	options.apply(parser)
	sp := &StreamParser{
		p: parser,
	}
	sp.p.streamElementXPath = elemXPath
	sp.p.streamElementFilter = elemFilter
	return sp, nil
}

// Read returns a target node that satisfies the XPath specified by caller at
// StreamParser creation time. If there is no more satisfying target nodes after
// reading the rest of the XML document, io.EOF will be returned. At any time,
// any XML parsing error encountered will be returned, and the stream parsing
// stopped. Calling Read() after an error is returned (including io.EOF) results
// undefined behavior. Also note, due to the streaming nature, calling Read()
// will automatically remove any previous target node(s) from the document tree.
func (sp *StreamParser) Read() (*Node, error) {
	// Because this is a streaming read, we need to release/remove last
	// target node from the node tree to free up memory.
	if sp.p.streamNode != nil {
		// We need to remove all siblings before the current stream node,
		// because the document may contain unwanted nodes between the target
		// ones (for example new line text node), which would otherwise
		// accumulate as first childs, and slow down the stream over time
		for sp.p.streamNode.PrevSibling != nil {
			RemoveFromTree(sp.p.streamNode.PrevSibling)
		}
		sp.p.prev = sp.p.streamNode.Parent
		RemoveFromTree(sp.p.streamNode)
		sp.p.streamNode = nil
		sp.p.streamNodePrev = nil
	}
	return sp.p.parse()
}
