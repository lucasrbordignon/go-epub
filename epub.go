// Package epub reads EPUB archives without extracting them to disk.
package epub

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"strings"
)

var (
	ErrInvalidEPUB = errors.New("invalid EPUB")
	ErrUnsafePath = errors.New("unsafe publication path")
	ErrLimitExceeded = errors.New("publication limit exceeded")
	ErrResourceNotFound = errors.New("resource not found")
	ErrUnsupportedEncryption = errors.New("unsupported publication encryption")
	ErrClosed = errors.New("publication is closed")
)

type Limits struct {
	Archive, Expanded, Resource, XML int64
	Entries, Depth, Ratio int
}

func DefaultLimits() Limits {
	return Limits{512 << 20, 2 << 30, 128 << 20, 16 << 20, 20000, 128, 200}
}

type Option func(*Limits)

func WithLimits(limits Limits) Option { return func(current *Limits) { *current = limits } }

type Book struct {
	files map[string]*zip.File
	resources map[string]Resource
	owner io.Closer
	limits Limits
	closed bool
	version, layout, cover string
	metadata Metadata
	manifest []Resource
	spine []SpineItem
	toc []NavigationItem
	warnings []string
}

func Open(filename string, options ...Option) (*Book, error) {
	file, err := os.Open(filename)
	if err != nil { return nil, err }
	stat, err := file.Stat()
	if err != nil { file.Close(); return nil, err }
	book, err := OpenReader(file, stat.Size(), options...)
	if err != nil { file.Close(); return nil, err }
	book.owner = file
	return book, nil
}

// OpenReader borrows source for the lifetime of the returned book.
func OpenReader(source io.ReaderAt, size int64, options ...Option) (*Book, error) {
	limits := DefaultLimits()
	for _, option := range options { option(&limits) }
	if size <= 0 { return nil, ErrInvalidEPUB }
	if size > limits.Archive || limits.Expanded <= 0 || limits.Resource <= 0 || limits.XML <= 0 ||
		limits.Entries <= 0 || limits.Ratio <= 0 || limits.Depth <= 0 {
		return nil, ErrLimitExceeded
	}
	archive, err := zip.NewReader(source, size)
	if err != nil { return nil, fmt.Errorf("%w: %v", ErrInvalidEPUB, err) }
	if len(archive.File) > limits.Entries { return nil, ErrLimitExceeded }
	book := &Book{limits: limits, files: make(map[string]*zip.File), resources: make(map[string]Resource)}
	var expanded uint64
	for _, file := range archive.File {
		name := strings.TrimSuffix(file.Name, "/")
		if !safeName(name) || file.Mode()&os.ModeSymlink != 0 { return nil, fmt.Errorf("%w: %q", ErrUnsafePath, file.Name) }
		if file.FileInfo().IsDir() { continue }
		if _, exists := book.files[name]; exists { return nil, fmt.Errorf("%w: duplicate %q", ErrInvalidEPUB, name) }
		if file.UncompressedSize64 > uint64(limits.Resource) ||
			file.UncompressedSize64 > uint64(limits.Expanded)-expanded ||
			(file.CompressedSize64 == 0 && file.UncompressedSize64 > 0) ||
			(file.CompressedSize64 > 0 && file.UncompressedSize64/file.CompressedSize64 > uint64(limits.Ratio)) {
			return nil, fmt.Errorf("%w: %q", ErrLimitExceeded, name)
		}
		expanded += file.UncompressedSize64
		book.files[name] = file
	}
	if err := book.parse(); err != nil { return nil, err }
	return book, nil
}

func safeName(name string) bool {
	if name == "" || strings.HasPrefix(name, "/") || strings.ContainsAny(name, "\\:\x00") { return false }
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." { return false }
	}
	return true
}

func resolve(base, ref string) (string, string, error) {
	u, err := url.Parse(ref)
	if err != nil || u.IsAbs() || u.Host != "" || u.RawQuery != "" || strings.HasPrefix(u.Path, "/") ||
		strings.ContainsAny(u.Path, "\\:\x00") {
		return "", "", ErrUnsafePath
	}
	target := base
	if u.Path != "" { target = path.Join(path.Dir(base), u.Path) }
	if !safeName(target) { return "", "", ErrUnsafePath }
	return target, u.Fragment, nil
}

func (book *Book) Close() error {
	if book.closed { return nil }
	book.closed = true
	if book.owner != nil { return book.owner.Close() }
	return nil
}

func (book *Book) Version() string { return book.version }
func (book *Book) Layout() string { return book.layout }
func (book *Book) Warnings() []string { return append([]string(nil), book.warnings...) }

type Resource struct { ID, Path, MediaType, Properties string }
type SpineItem struct { IDRef, Properties string; Linear bool }
type NavigationItem struct { Label, Path, Fragment string; Children []NavigationItem }

func (book *Book) Manifest() []Resource { return append([]Resource(nil), book.manifest...) }
func (book *Book) Spine() []SpineItem { return append([]SpineItem(nil), book.spine...) }
func (book *Book) TOC() []NavigationItem { return cloneTOC(book.toc) }

func cloneTOC(items []NavigationItem) []NavigationItem {
	result := append([]NavigationItem(nil), items...)
	for i := range result { result[i].Children = cloneTOC(result[i].Children) }
	return result
}

func (book *Book) Resource(id string) (Resource, bool) {
	for _, item := range book.manifest { if item.ID == id { return item, true } }
	return Resource{}, false
}

func (book *Book) Cover() (Resource, io.ReadCloser, error) {
	resource := book.resources[book.cover]
	stream, err := book.OpenResource(book.cover)
	return resource, stream, err
}

// OpenResource accepts a canonical manifest path returned by the book.
func (book *Book) OpenResource(name string) (io.ReadCloser, error) {
	if book.closed { return nil, ErrClosed }
	if !safeName(name) { return nil, ErrUnsafePath }
	if _, ok := book.resources[name]; !ok { return nil, ErrResourceNotFound }
	return book.open(name, book.limits.Resource)
}

func (book *Book) open(name string, limit int64) (io.ReadCloser, error) {
	file, ok := book.files[name]
	if !ok { return nil, fmt.Errorf("%w: %q", ErrResourceNotFound, name) }
	if file.UncompressedSize64 > uint64(limit) { return nil, ErrLimitExceeded }
	stream, err := file.Open()
	if err != nil { return nil, err }
	return &boundedReader{ReadCloser: stream, remaining: int64(file.UncompressedSize64)}, nil
}

type boundedReader struct {
	io.ReadCloser
	remaining int64
}

func (reader *boundedReader) Read(p []byte) (int, error) {
	if len(p) == 0 { return 0, nil }
	if reader.remaining == 0 {
		var extra [1]byte
		n, err := reader.ReadCloser.Read(extra[:])
		if n > 0 { return 0, ErrLimitExceeded }
		return 0, err
	}
	if int64(len(p)) > reader.remaining { p = p[:reader.remaining] }
	n, err := reader.ReadCloser.Read(p)
	reader.remaining -= int64(n)
	return n, err
}
