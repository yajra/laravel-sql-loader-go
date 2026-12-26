package sqlloader

import (
	"bytes"
	"regexp"
	"strings"

	"go.yajrabox.com/oracle"
)

// Mode is the SQL*Loader table loading method.
type Mode string

const (
	// Insert produces TRUNCATE, as in the PHP package. It empties the table.
	Insert Mode = "INSERT"
	// Append adds rows to the table. This is the default.
	Append Mode = "APPEND"
	// Replace deletes the table's rows first.
	Replace Mode = "REPLACE"
	// Truncate truncates the table first.
	Truncate Mode = "TRUNCATE"
)

func (m Mode) method() string {
	if m == Insert {
		return string(Truncate)
	}
	return string(m)
}

// InputFile is one INFILE clause. Values are written to the control file as
// given, so build them from trusted input.
type InputFile struct {
	Path, BadFile, DiscardFile, DiscardMax string
	// OSFileProcClause is the operating system file processing clause.
	OSFileProcClause string
}

func (f InputFile) String() string {
	clause := "INFILE '" + f.Path + "'"
	if f.Path == "*" {
		clause = "INFILE *"
	}
	if f.OSFileProcClause != "" {
		clause += ` "` + f.OSFileProcClause + `"`
	}
	if f.BadFile != "" {
		clause += " BADFILE '" + f.BadFile + "'"
	}
	if f.DiscardFile != "" {
		clause += " DISCARDFILE '" + f.DiscardFile + "'"
	}
	if f.DiscardMax != "" {
		clause += " DISCARDMAX " + f.DiscardMax
	}
	return clause
}

// Table is one INTO TABLE clause. Its clauses are written to the control file
// as given, so build them from trusted input.
type Table struct {
	// Name is the table to load. Loader.Into quotes it for the connection.
	Name string
	// Columns is the field list.
	Columns []string
	// TerminatedBy and EnclosedBy delimit fields. Empty omits the clause.
	TerminatedBy, EnclosedBy string
	// Trailing treats missing trailing columns as null.
	Trailing bool
	// FormatOptions are the datetime formats at the table level.
	FormatOptions []string
	// When is a condition applied to each record.
	When string
	// CSV selects the CSV field format, WithoutEmbedded its variant that
	// forbids line breaks inside fields.
	CSV, WithoutEmbedded bool
}

func (t Table) String() string {
	var b strings.Builder
	b.WriteString("INTO TABLE " + t.Name + "\n")
	if t.When != "" {
		b.WriteString("WHEN " + t.When + "\n")
	}
	fields := ""
	if t.CSV {
		fields += " CSV WITH"
		if t.WithoutEmbedded {
			fields += "OUT"
		}
		fields += " EMBEDDED"
	}
	if t.TerminatedBy != "" {
		fields += " TERMINATED BY '" + t.TerminatedBy + "'"
	}
	if t.EnclosedBy != "" {
		fields += " OPTIONALLY ENCLOSED BY '" + t.EnclosedBy + "'"
	}
	if fields != "" {
		b.WriteString("FIELDS" + fields + "\n")
	}
	for _, option := range t.FormatOptions {
		b.WriteString(option + "\n")
	}
	if t.Trailing {
		b.WriteString("TRAILING NULLCOLS\n")
	}
	b.WriteString("(\n")
	if len(t.Columns) > 0 {
		b.WriteString("  " + strings.Join(t.Columns, ",\n  ") + "\n")
	}
	b.WriteString(")\n")
	return b.String()
}

func controlFile(options []string, characterset string, files []InputFile, mode Mode, tables []Table, data [][]any) (string, error) {
	var b bytes.Buffer
	b.WriteString("OPTIONS(" + strings.Join(options, ", ") + ")\nLOAD DATA\n")
	if characterset != "" {
		b.WriteString("CHARACTERSET " + characterset)
	}
	b.WriteByte('\n')
	for i, file := range files {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(file.String())
	}
	b.WriteString("\n" + mode.method() + "\n")
	for i, table := range tables {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(table.String())
	}
	b.WriteByte('\n')
	if len(data) == 0 {
		return b.String(), nil
	}
	b.WriteString("BEGINDATA\n")
	for _, row := range data {
		if err := writeRecord(&b, row, CSVFormat{}); err != nil {
			return "", err
		}
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}

var dateType = regexp.MustCompile(`^(date|datetime|timestamp(\(\d\))?)$`)

// headerColumns turns file headers into a field list using the table's
// columns. Unknown headers become FILLER.
func headerColumns(headers []string, columns []oracle.ColumnInfo) []string {
	byName := make(map[string]oracle.ColumnInfo, len(columns))
	for _, column := range columns {
		byName[column.Name] = column
	}
	fields := make([]string, len(headers))
	for i, header := range headers {
		name := asciiLower(header)
		field := `"` + asciiUpper(name) + `"`
		column, ok := byName[name]
		switch {
		case !ok:
			field += " FILLER"
		case dateType.MatchString(column.TypeName):
			field += " DATE"
		case !column.Nullable && column.TypeName == "char" && column.Length == 1:
			value := ""
			if column.Default != nil {
				value = strings.TrimSpace(*column.Default)
			}
			if value == "" {
				value = "'0'"
			}
			field += ` "DECODE(:` + name + `, '', ` + value + `, :` + name + `)"`
		}
		fields[i] = field
	}
	return fields
}

// PHP changes only ASCII letters.
func asciiLower(s string) string { return shift(s, 'A', 'Z', 'a'-'A') }
func asciiUpper(s string) string { return shift(s, 'a', 'z', -('a' - 'A')) }

func shift(s string, first, last, by rune) string {
	b := []byte(s)
	for i, c := range b {
		if rune(c) >= first && rune(c) <= last {
			b[i] = byte(rune(c) + by)
		}
	}
	return string(b)
}
