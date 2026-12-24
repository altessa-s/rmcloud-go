// Copyright 2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package domain

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Schema is the index file's own header. It is the digit in the file, not
// the root path's v3 or v4.
type Schema string

// The two index schemas this client reads.
const (
	SchemaV3 Schema = "3"
	SchemaV4 Schema = "4"
)

// Entry is one line of an index: hash:type:documentID:subfiles:size.
// Type is kept as it arrived. It does not say whether the record is a
// document; see [Entry.IsDocument].
type Entry struct {
	Hash       string
	Type       string
	DocumentID string
	Subfiles   int
	Size       int64
}

// Index is a parsed .docSchema file. Entries is the list that was there.
// Declared is the count a v4 file names on its count line, or nil for v3;
// it is kept so a caller can report a file that disagrees with itself.
type Index struct {
	Schema   Schema
	Entries  []Entry
	Declared *int
}

// CountMismatch reports a v4 count line that names a different number of
// records than the file carries.
func (ix Index) CountMismatch() bool {
	return ix.Declared != nil && *ix.Declared != len(ix.Entries)
}

// Addressing is which of an index's two hashes matched the address it was
// fetched by.
type Addressing int

const (
	// ByFileHash is the SHA-256 of the file's bytes.
	ByFileHash Addressing = iota
	// ByNodeHash is the SHA-256 of the children's hashes.
	ByNodeHash
)

// FileName is the identifier's last component. Empty pieces from a trailing
// or repeated slash are skipped. A name that is only slashes is returned as
// it stands.
func (e Entry) FileName() string {
	var last string

	found := false

	for part := range strings.SplitSeq(e.DocumentID, "/") {
		if part == "" {
			continue
		}

		last = part
		found = true
	}

	if !found {
		return e.DocumentID
	}

	return last
}

// FileExtension is the text after the last dot of [Entry.FileName]. A
// trailing dot has an empty extension. A dot before the last slash is not
// an extension.
func (e Entry) FileExtension() string {
	name := e.FileName()
	_, ext, _ := strings.CutLast(name, ".")

	return ext
}

// FileBaseName is [Entry.FileName] with the extension removed.
func (e Entry) FileBaseName() string {
	name := e.FileName()
	if base, _, found := strings.CutLast(name, "."); found {
		return base
	}

	return name
}

// IsDocument reports a root-index record whose name has no extension. The
// type field is not consulted: both "0" and "80000000" can mark the same
// kind of record.
func (e Entry) IsDocument() bool {
	return e.FileExtension() == ""
}

// Line is the record the way the file spells it.
func (e Entry) Line() string {
	return string(e.appendLine(make([]byte, 0, len(e.Hash)+len(e.Type)+len(e.DocumentID)+entryNumbersMax)))
}

// entrySeparators is the number of colons in an index record.
const entrySeparators = 4

// entryNumbersMax is room for the four separators and both integers.
const entryNumbersMax = entrySeparators + 2*20

// appendLine appends [Entry.Line] to dst.
func (e Entry) appendLine(dst []byte) []byte {
	dst = append(dst, e.Hash...)
	dst = append(dst, ':')
	dst = append(dst, e.Type...)
	dst = append(dst, ':')
	dst = append(dst, e.DocumentID...)
	dst = append(dst, ':')
	dst = strconv.AppendInt(dst, int64(e.Subfiles), 10)
	dst = append(dst, ':')

	return strconv.AppendInt(dst, e.Size, 10)
}

// IndexName is the rm-filename of a document index. The server answers 400
// for any other suffix. The whole document identifier is used, not its last
// component.
func IndexName(documentID string) string {
	return documentID + IndexNameSuffix
}

// IndexName is [IndexName] for this record's document.
func (e Entry) IndexName() string {
	return IndexName(e.DocumentID)
}

// Entry returns the first record whose extension is ext.
func (ix Index) Entry(ext string) (Entry, bool) {
	for _, e := range ix.Entries {
		if e.FileExtension() == ext {
			return e, true
		}
	}

	return Entry{}, false
}

// Parse reads an index. Schema 3 and 4 are accepted. A v4 count line is
// required and checked, and its count is kept in [Index.Declared] rather
// than enforced. Empty lines after that count line are skipped.
func Parse(text string) (Index, error) {
	lines := newIndexLines(text)
	header, _ := lines.next()

	ix := Index{Schema: Schema(strings.TrimSpace(header))}
	switch ix.Schema {
	case SchemaV3:
	case SchemaV4:
		raw, _ := lines.next()
		line := strings.TrimSpace(raw)

		count, ok := countedRecords(line)
		if !ok {
			return Index{}, MalformedIndex(line, countLineReason)
		}

		ix.Declared = new(count)
	case "":
		return Index{}, MalformedIndex("", "empty index")
	default:
		return Index{}, UnsupportedSchema(string(ix.Schema))
	}

	for raw, more := lines.next(); more; raw, more = lines.next() {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}

		entry, err := ParseEntry(line)
		if err != nil {
			return Index{}, err
		}

		if ix.Entries == nil {
			// Four separators per record bound the estimate even in a file of blank lines.
			capacity := min(strings.Count(text, ":")/entrySeparators, len(text)/entryNumbersMax+1)
			ix.Entries = make([]Entry, 0, capacity)
		}

		ix.Entries = append(ix.Entries, entry)
	}

	return ix, nil
}

// countLineReason is the reason given for a malformed count line.
const countLineReason = "expected a v4 count line of the form 0:<owner>:<count>:<size>"

// countedRecords reads a v4 count line. The owner is not checked: it is "."
// for the root and a document id inside a document, and the parser is handed
// both. A number that does not fit, or a negative count or size, is not a
// count line at all.
//
// A leading '+' on a number is accepted.
func countedRecords(line string) (int, bool) {
	var fields [4]string
	if splitFields(line, fields[:]) != len(fields) || fields[0] != FileType {
		return 0, false
	}

	count, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || count < 0 || count > int64(math.MaxInt) {
		return 0, false
	}

	size, err := strconv.ParseInt(fields[3], 10, 64)
	if err != nil || size < 0 {
		return 0, false
	}

	return int(count), true
}

// ParseEntry reads one record. Five fields, two of them integers. The values
// are kept as they arrive: refusing one odd record would fail the whole
// index, and for the root that is the library.
func ParseEntry(line string) (Entry, error) {
	var fields [5]string
	if n := splitFields(line, fields[:]); n != len(fields) {
		return Entry{}, MalformedIndex(line, fmt.Sprintf("expected 5 fields, got %d", n))
	}
	// Leading '+' is accepted; see countedRecords.
	subfiles, err := strconv.ParseInt(fields[3], 10, 64)
	if err != nil || subfiles > math.MaxInt || subfiles < math.MinInt {
		return Entry{}, MalformedIndex(line, "subfiles field is not a number")
	}

	size, err := strconv.ParseInt(fields[4], 10, 64)
	if err != nil {
		return Entry{}, MalformedIndex(line, "size field is not a number")
	}

	return Entry{
		Hash:       fields[0],
		Type:       fields[1],
		DocumentID: fields[2],
		Subfiles:   int(subfiles),
		Size:       size,
	}, nil
}

// splitFields cuts line at each ':' into fields without allocating. It
// returns how many fields strings.Split would have produced; only the first
// len(fields) are stored.
func splitFields(line string, fields []string) int {
	n := 0

	for {
		head, rest, found := strings.Cut(line, ":")
		if n < len(fields) {
			fields[n] = head
		}

		n++
		if !found {
			return n
		}

		line = rest
	}
}

// SerializeRoot writes a root index. The result is always schema 4, with
// owner ".". Records are ordered by documentID. The input slice is not
// reordered.
func SerializeRoot(entries []Entry) string {
	return serialize(entries, ".")
}

// SerializeDocument writes one document's index. The count line names id.
func SerializeDocument(entries []Entry, id string) string {
	return serialize(entries, id)
}

// serialize returns the v4 index text of entries for owner.
func serialize(entries []Entry, owner string) string {
	ordered := orderedEntries(entries)
	// The header and count lines take no more room than two records' numbers.
	const headerLines = 2

	size := len(SchemaV4) + len(owner) + headerLines*entryNumbersMax
	for _, entry := range ordered {
		size += len(entry.Hash) + len(entry.Type) + len(entry.DocumentID) + entryNumbersMax
	}

	b := make([]byte, 0, size)
	b = append(b, SchemaV4...)
	b = append(b, "\n0:"...)
	b = append(b, owner...)
	b = append(b, ':')
	b = strconv.AppendInt(b, int64(len(ordered)), 10)
	b = append(b, ':')
	b = strconv.AppendInt(b, totalBytes(ordered), 10)

	b = append(b, '\n')
	for _, entry := range ordered {
		b = entry.appendLine(b)
		b = append(b, '\n')
	}

	return string(b)
}

// orderedEntries returns a copy of entries sorted by document id.
func orderedEntries(entries []Entry) []Entry {
	ordered := slices.Clone(entries)
	slices.SortStableFunc(ordered, func(a, b Entry) int {
		return cmp.Compare(a.DocumentID, b.DocumentID)
	})

	return ordered
}

// totalBytes sums sizes and saturates at MaxInt64 when a sum overflows or
// underflows. The saturated step is the new total; later sizes are still
// added. A total that ends below
// zero is written as zero: a count line with a negative size does not
// parse, and the index would not read back.
func totalBytes(entries []Entry) int64 {
	var total int64

	for _, entry := range entries {
		n := entry.Size

		sum := total + n
		if (n > 0 && sum < total) || (n < 0 && sum > total) {
			total = math.MaxInt64
			continue
		}

		total = sum
	}

	return max(total, 0)
}

// DecodeIndex parses an index and holds it to the address the caller was
// given. The file hash wins. The node hash is the other address the service
// has used; a failure to compute it is a mismatch, not a hex error. A parse
// error is returned before either comparison. The [Addressing] says which
// hash matched.
func DecodeIndex(data []byte, expected string) (Index, Addressing, error) {
	if !utf8.Valid(data) {
		return Index{}, ByFileHash, MalformedIndex("", "index is not UTF-8")
	}

	index, err := Parse(string(data))
	if err != nil {
		return Index{}, ByFileHash, err
	}

	fileHash := BlobHash(data)
	if strings.EqualFold(fileHash, expected) {
		return index, ByFileHash, nil
	}

	if node, err := NodeHash(index.Entries); err == nil && strings.EqualFold(node, expected) {
		return index, ByNodeHash, nil
	}

	return Index{}, ByFileHash, HashMismatch(expected, fileHash)
}

// indexLines recognizes LF, CR, VT, FF, NEL, LS, and PS, with CR LF as one break.
type indexLines struct {
	rest string
	more bool // a trailing break leaves one empty line
}

// newIndexLines returns an iterator over the lines of text.
func newIndexLines(text string) indexLines {
	// Each invalid byte historically decodes to a separate replacement rune.
	if !utf8.ValidString(text) {
		text = string([]rune(text))
	}

	return indexLines{rest: text, more: text != ""}
}

// next returns the next line without its terminator. The boolean is false when no lines are left.
func (lines *indexLines) next() (string, bool) {
	if !lines.more {
		return "", false
	}

	text := lines.rest
	for i, r := range text {
		if isNewline(r) {
			end := i + utf8.RuneLen(r)
			if r == '\r' && end < len(text) && text[end] == '\n' {
				end++
			}

			lines.rest = text[end:]

			return text[:i], true
		}
	}

	lines.rest = ""
	lines.more = false

	return text, true
}

// isNewline reports whether r ends a line.
func isNewline(r rune) bool {
	switch r {
	case '\n', '\r', '\v', '\f', '\u0085', '\u2028', '\u2029':
		return true
	default:
		return false
	}
}
