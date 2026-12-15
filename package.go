package epub

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"strings"
	"unicode/utf16"
)

type Metadata struct {
	Titles, Creators, Languages, Subjects []string
	Identifiers []Identifier
	Publisher, Date, Description, Series, SeriesPosition string
}

type Identifier struct { Scheme, Value string; Primary bool }

func (book *Book) Metadata() Metadata {
	m := book.metadata
	m.Titles = append([]string(nil), m.Titles...)
	m.Creators = append([]string(nil), m.Creators...)
	m.Languages = append([]string(nil), m.Languages...)
	m.Subjects = append([]string(nil), m.Subjects...)
	m.Identifiers = append([]Identifier(nil), m.Identifiers...)
	return m
}

type element struct {
	name string
	attrs []xml.Attr
	children []*element
	text strings.Builder
}

func (e *element) attr(name string) string {
	for _, a := range e.attrs { if a.Name.Local == name { return a.Value } }
	return ""
}

func (e *element) child(name string) *element {
	for _, child := range e.children { if child.name == name { return child } }
	return nil
}

func (book *Book) document(name string) (*element, error) {
	stream, err := book.open(name, book.limits.XML)
	if err != nil { return nil, err }
	defer stream.Close()
	raw, err := io.ReadAll(stream)
	if err != nil { return nil, err }
	utf16Input := len(raw) >= 2 && ((raw[0] == 0xff && raw[1] == 0xfe) || (raw[0] == 0xfe && raw[1] == 0xff))
	if utf16Input {
		if len(raw)%2 != 0 { return nil, ErrInvalidEPUB }
		units := make([]uint16, 0, (len(raw)-2)/2)
		for i := 2; i < len(raw); i += 2 {
			hi, lo := raw[i], raw[i+1]
			if raw[0] == 0xff { hi, lo = lo, hi }
			units = append(units, uint16(hi)<<8|uint16(lo))
		}
		raw = []byte(string(utf16.Decode(units)))
	}
	raw = bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf})
	decoder := xml.NewDecoder(bytes.NewReader(raw))
	decoder.CharsetReader = func(label string, input io.Reader) (io.Reader, error) {
		switch strings.ToLower(label) {
		case "utf-16", "utf-16le", "utf-16be":
			if utf16Input { return input, nil }
		case "iso-8859-1", "latin1", "latin-1":
			data, err := io.ReadAll(input)
			if err != nil { return nil, err }
			runes := make([]rune, len(data))
			for i, b := range data { runes[i] = rune(b) }
			return strings.NewReader(string(runes)), nil
		case "us-ascii":
			return input, nil
		}
		return nil, fmt.Errorf("unsupported XML encoding %q", label)
	}
	var root *element
	var stack []*element
	for {
		token, err := decoder.Token()
		if err == io.EOF { break }
		if err != nil { return nil, fmt.Errorf("%w: %s: %v", ErrInvalidEPUB, name, err) }
		switch value := token.(type) {
		case xml.StartElement:
			if len(stack) >= book.limits.Depth { return nil, ErrLimitExceeded }
			node := &element{name: value.Name.Local, attrs: value.Attr}
			if len(stack) == 0 {
				if root != nil { return nil, ErrInvalidEPUB }
				root = node
			} else {
				parent := stack[len(stack)-1]
				parent.children = append(parent.children, node)
			}
			stack = append(stack, node)
		case xml.EndElement:
			stack = stack[:len(stack)-1]
		case xml.CharData:
			if len(stack) > 0 { stack[len(stack)-1].text.Write(value) }
		}
	}
	if root == nil { return nil, ErrInvalidEPUB }
	return root, nil
}

func (book *Book) parse() error {
	if _, encrypted := book.files["META-INF/encryption.xml"]; encrypted {
		encryption, err := book.document("META-INF/encryption.xml")
		if err != nil { return err }
		if err := checkEncryption(encryption); err != nil { return err }
		book.warnings = append(book.warnings, "Obfuscated fonts may need a fallback font")
	}
	container, err := book.document("META-INF/container.xml")
	if err != nil { return err }
	rootfiles := container.child("rootfiles")
	if rootfiles == nil || rootfiles.child("rootfile") == nil { return ErrInvalidEPUB }
	packagePath := rootfiles.child("rootfile").attr("full-path")
	if !safeName(packagePath) { return ErrUnsafePath }
	pkg, err := book.document(packagePath)
	if err != nil { return err }
	if pkg.name != "package" { return ErrInvalidEPUB }
	book.version = pkg.attr("version")
	book.layout = "reflowable"
	var coverID string
	if metadata := pkg.child("metadata"); metadata != nil {
		coverID = book.parseMetadata(metadata, pkg.attr("unique-identifier"))
	}
	manifest, spine := pkg.child("manifest"), pkg.child("spine")
	if manifest == nil || spine == nil { return ErrInvalidEPUB }
	var navPath string
	ids := make(map[string]bool)
	for _, item := range manifest.children {
		if item.name != "item" { continue }
		href, _, err := resolve(packagePath, item.attr("href"))
		if err != nil || item.attr("href") == "" || book.files[href] == nil {
			book.warnings = append(book.warnings, "Skipped unresolved manifest item: "+item.attr("id"))
			continue
		}
		r := Resource{item.attr("id"), href, item.attr("media-type"), item.attr("properties")}
		if ids[r.ID] { return ErrInvalidEPUB }
		ids[r.ID] = true
		book.manifest = append(book.manifest, r)
		book.resources[href] = r
		if hasWord(r.Properties, "nav") { navPath = href }
		if hasWord(r.Properties, "cover-image") || (book.cover == "" && r.ID == coverID) { book.cover = href }
	}
	for _, item := range spine.children {
		if id := item.attr("idref"); item.name == "itemref" && ids[id] {
			book.spine = append(book.spine, SpineItem{id, item.attr("properties"), item.attr("linear") != "no"})
		}
	}
	if len(book.spine) == 0 { return ErrInvalidEPUB }
	if book.cover == "" { book.cover = book.guideCover(pkg, packagePath) }
	book.parseNavigation(navPath, spine.attr("toc"))
	return nil
}

func hasWord(text, word string) bool {
	for _, field := range strings.Fields(text) { if field == word { return true } }
	return false
}

func checkEncryption(node *element) error {
	if node.name == "EncryptedData" {
		method := node.child("EncryptionMethod")
		if method == nil { return ErrUnsupportedEncryption }
		switch method.attr("Algorithm") {
		case "http://www.idpf.org/2008/embedding", "http://ns.adobe.com/pdf/enc#RC":
		default:
			return ErrUnsupportedEncryption
		}
	}
	for _, child := range node.children {
		if err := checkEncryption(child); err != nil { return err }
	}
	return nil
}

func (book *Book) guideCover(pkg *element, packagePath string) string {
	if guide := pkg.child("guide"); guide != nil {
		for _, ref := range guide.children {
			if !hasWord(ref.attr("type"), "cover") { continue }
			target, _, err := resolve(packagePath, ref.attr("href"))
			if resource, exists := book.resources[target]; err == nil && exists && strings.HasPrefix(resource.MediaType, "image/") {
				return target
			}
		}
	}
	return ""
}

func (book *Book) parseMetadata(root *element, unique string) string {
	m := &book.metadata
	var cover, collectionID string
	for _, field := range root.children {
		value := strings.TrimSpace(field.text.String())
		switch field.name {
		case "title": m.Titles = append(m.Titles, value)
		case "creator": m.Creators = append(m.Creators, value)
		case "language": m.Languages = append(m.Languages, value)
		case "subject": m.Subjects = append(m.Subjects, value)
		case "identifier": m.Identifiers = append(m.Identifiers, Identifier{field.attr("scheme"), value, unique != "" && field.attr("id") == unique})
		case "publisher": m.Publisher = value
		case "date": m.Date = value
		case "description": m.Description = value
		case "meta":
			switch field.attr("name") {
			case "cover": cover = field.attr("content")
			case "calibre:series": m.Series = field.attr("content")
			case "calibre:series_index": m.SeriesPosition = field.attr("content")
			}
			switch field.attr("property") {
			case "rendition:layout": if value == "pre-paginated" { book.layout = "fixed" }
			case "belongs-to-collection":
				if collectionID == "" { m.Series, collectionID = value, field.attr("id") }
			}
		}
	}
	for _, field := range root.children {
		if collectionID != "" && field.attr("refines") == "#"+collectionID && field.attr("property") == "group-position" {
			m.SeriesPosition = strings.TrimSpace(field.text.String())
		}
	}
	return cover
}

func (book *Book) parseNavigation(navPath, ncxID string) {
	if navPath != "" {
		if root, err := book.document(navPath); err == nil {
			if nav := findNav(root); nav != nil {
				book.toc = book.navigation(nav.child("ol"), navPath, false)
			}
		}
	}
	if len(book.toc) == 0 {
		if ncx, ok := book.Resource(ncxID); ok {
			if root, err := book.document(ncx.Path); err == nil {
				book.toc = book.navigation(root.child("navMap"), ncx.Path, true)
			}
		}
	}
	if len(book.toc) == 0 {
		for _, item := range book.spine {
			if r, ok := book.Resource(item.IDRef); ok {
				book.toc = append(book.toc, NavigationItem{Label: r.ID, Path: r.Path})
			}
		}
	}
}

func findNav(root *element) *element {
	if root.name == "nav" && hasWord(root.attr("type"), "toc") { return root }
	for _, child := range root.children {
		if nav := findNav(child); nav != nil { return nav }
	}
	return nil
}

func (book *Book) navigation(root *element, base string, ncx bool) []NavigationItem {
	var items []NavigationItem
	if root == nil { return items }
	for _, entry := range root.children {
		var label, link, nested *element
		var href string
		if ncx && entry.name == "navPoint" {
			if node := entry.child("navLabel"); node != nil { label = node.child("text") }
			link, nested = entry.child("content"), entry
			if link != nil { href = link.attr("src") }
		} else if !ncx && entry.name == "li" {
			link, nested = entry.child("a"), entry.child("ol")
			label = link
			if label == nil { label = entry.child("span") }
			if link != nil { href = link.attr("href") }
		} else { continue }
		item := NavigationItem{Children: book.navigation(nested, base, ncx)}
		if label != nil { item.Label = strings.TrimSpace(label.text.String()) }
		if href != "" {
			target, fragment, err := resolve(base, href)
			if _, valid := book.resources[target]; err == nil && valid { item.Path, item.Fragment = target, fragment }
		}
		if item.Path != "" || len(item.Children) > 0 { items = append(items, item) }
	}
	return items
}
