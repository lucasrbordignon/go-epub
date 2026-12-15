package epub

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"os"
	"testing"
)

const testContainer = `<container><rootfiles><rootfile full-path="OPS/book.opf"/></rootfiles></container>`
const epub2Package = `<package version="2.0"><metadata><title>Second edition</title><meta name="cover" content="cover"/></metadata><manifest><item id="body" href="text.xhtml" media-type="application/xhtml+xml"/><item id="ncx" href="toc.ncx" media-type="application/x-dtbncx+xml"/><item id="cover" href="cover.png" media-type="image/png"/></manifest><spine toc="ncx"><itemref idref="body"/></spine></package>`
const testNCX = `<ncx><navMap><navPoint><navLabel><text>Chapter</text></navLabel><content src="text.xhtml#start"/><navPoint><navLabel><text>Subchapter</text></navLabel><content src="text.xhtml#sub"/></navPoint></navPoint></navMap></ncx>`

func archiveForTest(t testing.TB, entries map[string]string) []byte {
	t.Helper()
	var data bytes.Buffer
	w := zip.NewWriter(&data)
	for name, content := range entries {
		f, err := w.Create(name)
		if err != nil { t.Fatal(err) }
		if _, err := io.WriteString(f, content); err != nil { t.Fatal(err) }
	}
	if err := w.Close(); err != nil { t.Fatal(err) }
	return data.Bytes()
}

func TestEPUB2(t *testing.T) {
	data := archiveForTest(t, map[string]string{
		"META-INF/container.xml": testContainer, "OPS/book.opf": epub2Package,
		"OPS/text.xhtml": "<html/>", "OPS/toc.ncx": testNCX, "OPS/cover.png": "cover bytes",
	})
	book, err := OpenReader(bytes.NewReader(data), int64(len(data)))
	if err != nil { t.Fatal(err) }
	defer book.Close()
	toc := book.TOC()
	if book.Version() != "2.0" || len(toc) != 1 || toc[0].Fragment != "start" ||
		len(toc[0].Children) != 1 || toc[0].Children[0].Fragment != "sub" {
		t.Fatalf("unexpected navigation: %+v", toc)
	}
	resource, cover, err := book.Cover()
	if err != nil { t.Fatal(err) }
	defer cover.Close()
	body, err := io.ReadAll(cover)
	if err != nil || resource.MediaType != "image/png" || string(body) != "cover bytes" { t.Fatal(resource, string(body), err) }
}

func TestEPUB3(t *testing.T) {
	book, err := Open("testdata/m0.epub")
	if err != nil { t.Fatal(err) }
	defer book.Close()
	toc := book.TOC()
	if book.Version() != "3.0" || len(toc) != 1 || toc[0].Fragment != "passage" {
		t.Fatalf("unexpected navigation: %+v", toc)
	}
	if _, err := book.OpenResource("META-INF/container.xml"); !errors.Is(err, ErrResourceNotFound) {
		t.Fatalf("unexpected nonmanifest result: %v", err)
	}
}

func TestLimits(t *testing.T) {
	data := archiveForTest(t, map[string]string{"META-INF/container.xml": testContainer})
	limits := DefaultLimits()
	limits.Resource = 16
	if _, err := OpenReader(bytes.NewReader(data), int64(len(data)), WithLimits(limits)); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("unexpected resource limit result: %v", err)
	}
}

func TestSafeResourceNames(t *testing.T) {
	for _, name := range []string{"../outside", "/outside", "OPS/../outside", "OPS\\outside"} {
		if safeName(name) { t.Fatalf("accepted %q", name) }
	}
	stream := &boundedReader{ReadCloser: io.NopCloser(bytes.NewBufferString("abc")), remaining: 2}
	if _, err := io.ReadAll(stream); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("unexpected stream limit result: %v", err)
	}
}

func FuzzOpen(f *testing.F) {
	if data, err := os.ReadFile("testdata/m0.epub"); err == nil { f.Add(data) }
	f.Add([]byte("invalid EPUB"))
	f.Fuzz(func(t *testing.T, data []byte) {
		book, err := OpenReader(bytes.NewReader(data), int64(len(data)))
		if err == nil { book.Close() }
	})
}
