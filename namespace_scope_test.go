package xmlquery

import (
	"encoding/xml"
	"io"
	"strings"
	"testing"
)

func TestOutputRestoresNamespaceAfterChild(t *testing.T) {
	input := `<root xmlns:p="urn:test"><child xmlns:q="urn:test"><q:inside/></child><p:after p:id="v"/></root>`
	doc, err := Parse(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	d := xml.NewDecoder(strings.NewReader(doc.OutputXML(false)))
	found := false
	for {
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if x, ok := tok.(xml.StartElement); ok && x.Name.Local == "after" {
			found = true
			if x.Name.Space != "urn:test" {
				t.Errorf("namespace lost: %#v output%s", x.Name, doc.OutputXML(false))
			}
			if len(x.Attr) != 1 || x.Attr[0].Name != (xml.Name{Space: "urn:test", Local: "id"}) || x.Attr[0].Value != "v" {
				t.Errorf("attribute namespace/value lost: %#v", x.Attr)
			}
		}
	}
	if !found {
		t.Fatal("after missing")
	}
}

func TestNamespaceScopeAfterDefaultNamespaceChild(t *testing.T) {
	doc, err := Parse(strings.NewReader(`<root xmlns:p="urn:test"><child xmlns="urn:test"><inside/></child><p:after/></root>`))
	if err != nil {
		t.Fatal(err)
	}
	after := FindOne(doc, "//*[local-name()='after']")
	if after == nil {
		t.Fatal("after missing")
	}
	if after.Prefix != "p" || after.NamespaceURI != "urn:test" {
		t.Errorf("after=%#v", after)
	}
}

func TestStreamNamespaceScopeBetweenRecords(t *testing.T) {
	sp, err := CreateStreamParser(strings.NewReader(`<root xmlns:p="urn:test"><child xmlns:q="urn:test"><q:inside/></child><p:after/></root>`), "/root/*")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = sp.Read(); err != nil {
		t.Fatal(err)
	}
	n, err := sp.Read()
	if err != nil {
		t.Fatal(err)
	}
	if n.Data != "after" || n.Prefix != "p" || n.NamespaceURI != "urn:test" {
		t.Errorf("unexpected streamed node: %#v", n)
	}
	if _, err = sp.Read(); err != io.EOF {
		t.Errorf("want EOF, got %v", err)
	}
}

func TestNestedNamespaceAliasScope(t *testing.T) {
	doc, err := Parse(strings.NewReader(`<root xmlns:p="urn:test"><child xmlns:q="urn:test"><grandchild xmlns:r="urn:test"><r:inside/></grandchild><q:middle q:id="inner"/></child><p:after p:id="outer"/></root>`))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, prefix, value string }{{"middle", "q", "inner"}, {"after", "p", "outer"}} {
		n := FindOne(doc, "//*[local-name()='"+tc.name+"']")
		if n == nil {
			t.Fatal(tc.name)
		}
		if n.Prefix != tc.prefix || n.NamespaceURI != "urn:test" || n.SelectAttr(tc.prefix+":id") != tc.value {
			t.Errorf("namespace scope not restored for%s: %#v", tc.name, n)
		}
	}
	decoder := xml.NewDecoder(strings.NewReader(doc.OutputXML(false)))
	for {
		tok, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if n, ok := tok.(xml.StartElement); ok && (n.Name.Local == "middle" || n.Name.Local == "after") {
			if n.Name.Space != "urn:test" || len(n.Attr) != 1 || n.Attr[0].Name.Space != "urn:test" {
				t.Errorf("invalid roundtrip expanded names: %#v", n)
			}
		}
	}
}

func TestSharedNamespaceURIPreservesEveryPrefix(t *testing.T) {
	input := `<root xmlns:p="urn:test" xmlns:q="urn:test"><p:first/><q:second><deep p:id="p" q:id="q"/></q:second></root>`
	doc, err := Parse(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	first := FindOne(doc, "//*[local-name()='first']")
	if first == nil || first.Prefix != "p" || first.NamespaceURI != "urn:test" {
		t.Fatalf("first prefix lost: %#v", first)
	}
	second := FindOne(doc, "//*[local-name()='second']")
	if second == nil || second.Prefix != "q" || second.NamespaceURI != "urn:test" {
		t.Fatalf("second prefix lost: %#v", second)
	}
	deep := FindOne(doc, "//*[local-name()='deep']")
	if deep == nil || deep.SelectAttr("p:id") != "p" || deep.SelectAttr("q:id") != "q" {
		t.Fatalf("attribute prefixes lost: %#v", deep)
	}
	out := doc.OutputXML(false)
	for _, fragment := range []string{"<p:first", "<q:second", " p:id=\"p\"", " q:id=\"q\""} {
		if !strings.Contains(out, fragment) {
			t.Errorf("output missing %s: %s", fragment, out)
		}
	}
	// The serialized document must parse back with the same expanded names.
	decoder := xml.NewDecoder(strings.NewReader(out))
	for {
		tok, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("reparse failed: %v", err)
		}
		if se, ok := tok.(xml.StartElement); ok {
			if se.Name.Space != "" && se.Name.Space != "urn:test" {
				t.Errorf("unexpected namespace %q in %#v", se.Name.Space, se.Name)
			}
		}
	}
}

func TestSharedNamespaceURIWithSameLocalAttribute(t *testing.T) {
	doc, err := Parse(strings.NewReader(`<r xmlns:p="urn:t" xmlns:q="urn:t" p:a="1" q:a="2"><p:a q:a="3"/></r>`))
	if err != nil {
		t.Fatal(err)
	}
	child := FindOne(doc, "//*[local-name()='a']")
	if child == nil || child.Prefix != "p" {
		t.Fatalf("element prefix lost: %#v", child)
	}
	if child.SelectAttr("q:a") != "3" || child.SelectAttr("p:a") != "" {
		t.Fatalf("q:a attribute prefix collapsed: q:a=%q p:a=%q", child.SelectAttr("q:a"), child.SelectAttr("p:a"))
	}
	out := doc.OutputXML(false)
	if !strings.Contains(out, "<p:a q:a=\"3\"") {
		t.Fatalf("same-local attribute prefixes not preserved: %s", out)
	}
}

func TestPrefixedAttributeNamedXmlnsIsOrdinary(t *testing.T) {
	doc, err := Parse(strings.NewReader(`<r xmlns:p="urn:test" p:xmlns="ordinary"/>`))
	if err != nil {
		t.Fatal(err)
	}
	r := FindOne(doc, "//r")
	if r == nil || r.SelectAttr("p:xmlns") != "ordinary" {
		t.Fatalf("p:xmlns not treated as a regular attribute: %#v", r)
	}
	nodes := Find(doc, "//@*")
	if len(nodes) != 1 || nodes[0].Prefix != "p" || nodes[0].Data != "xmlns" {
		t.Fatalf("p:xmlns missing from the attribute axis: %#v", nodes)
	}
}

func TestDefaultNamespaceRebindAcrossScopes(t *testing.T) {
	doc, err := Parse(strings.NewReader(`<a xmlns="urn:1"><b xmlns="urn:2"><x/></b><y/></a>`))
	if err != nil {
		t.Fatal(err)
	}
	b := FindOne(doc, "//*[local-name()='b']")
	if b == nil || b.Prefix != "" || b.NamespaceURI != "urn:2" {
		t.Fatalf("rebound default namespace lost: %#v", b)
	}
	y := FindOne(doc, "//*[local-name()='y']")
	if y == nil || y.NamespaceURI != "urn:1" {
		t.Fatalf("outer default namespace not restored: %#v", y)
	}
	out := doc.OutputXML(false)
	if !strings.Contains(out, `xmlns="urn:2"`) || !strings.Contains(out, `xmlns="urn:1"`) {
		t.Fatalf("default namespace declarations missing: %s", out)
	}
}
