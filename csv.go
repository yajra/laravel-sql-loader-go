package sqlloader

import (
	"bufio"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"
)

// CSVFormat customizes CSVFile.AppendWith. Zero fields keep the defaults,
// which are a comma, a double quote, a backslash and a newline.
type CSVFormat struct {
	Separator, Enclosure, Escape byte
	EOL                          string
}

// CSVFile writes the CSV dialect SQL*Loader control files expect. Methods
// chain, keep the first error and return it from Close.
type CSVFile struct {
	path string
	file *os.File
	err  error
}

// CreateCSV creates or empties a CSV file, along with its directory.
func CreateCSV(path string) *CSVFile {
	return openCSV(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC)
}

// AppendCSV opens a CSV file for adding rows, creating it when missing.
func AppendCSV(path string) *CSVFile {
	return openCSV(path, os.O_RDWR|os.O_CREATE|os.O_APPEND)
}

func openCSV(path string, flag int) *CSVFile {
	c := &CSVFile{path: path}
	if c.err = os.MkdirAll(filepath.Dir(path), 0o755); c.err == nil {
		c.file, c.err = os.OpenFile(path, flag, 0o644)
	}
	return c
}

// Path returns the file's path.
func (c *CSVFile) Path() string { return c.path }

// Err returns the first error from opening or writing the file.
func (c *CSVFile) Err() error { return c.err }

// IsEmpty reports whether the file has no contents.
func (c *CSVFile) IsEmpty() bool {
	info, err := os.Stat(c.path)
	return err == nil && info.Size() == 0
}

// Headers writes the header row unless the file already has contents.
func (c *CSVFile) Headers(names ...string) *CSVFile {
	if c.err != nil || !c.IsEmpty() {
		return c
	}
	row := make([]any, len(names))
	for i, name := range names {
		row[i] = name
	}
	return c.Append(row...)
}

// Append writes one row. Nil is an empty field, booleans are 1 or empty and
// times use YYYY-MM-DD HH24:MI:SS.
func (c *CSVFile) Append(fields ...any) *CSVFile { return c.AppendWith(CSVFormat{}, fields...) }

// AppendWith writes one row using another format.
func (c *CSVFile) AppendWith(format CSVFormat, fields ...any) *CSVFile {
	return c.write([][]any{fields}, format)
}

// Insert writes several rows.
func (c *CSVFile) Insert(rows [][]any) *CSVFile { return c.write(rows, CSVFormat{}) }

func (c *CSVFile) write(rows [][]any, format CSVFormat) *CSVFile {
	if c.err != nil {
		return c
	}
	w := bufio.NewWriter(c.file)
	for _, row := range rows {
		if c.err = writeRecord(w, row, format); c.err != nil {
			break
		}
	}
	// Keep the rows before an invalid one, as separate appends would.
	c.err = errors.Join(c.err, w.Flush())
	return c
}

// Get returns the file's contents.
func (c *CSVFile) Get() (string, error) {
	if c.err != nil {
		return "", c.err
	}
	contents, err := os.ReadFile(c.path)
	return string(contents), err
}

// Close closes the file and returns the first error. Close it before loading.
func (c *CSVFile) Close() error {
	if c.file != nil {
		c.err = errors.Join(c.err, c.file.Close())
		c.file = nil
	}
	if c.err != nil {
		return fmt.Errorf("sqlloader: csv [%s]: %w", c.path, c.err)
	}
	// A later write must fail instead of reaching a nil file.
	c.err = os.ErrClosed
	return nil
}

type stringWriter interface {
	io.StringWriter
	io.ByteWriter
}

func writeRecord(w stringWriter, fields []any, format CSVFormat) error {
	if format.Separator == 0 {
		format.Separator = ','
	}
	if format.Enclosure == 0 {
		format.Enclosure = '"'
	}
	if format.Escape == 0 {
		format.Escape = '\\'
	}
	if format.EOL == "" {
		format.EOL = "\n"
	}
	special := string([]byte{format.Separator, format.Enclosure, format.Escape}) + "\n\r\t "
	var record strings.Builder
	for i, field := range fields {
		text, err := fieldText(field)
		if err != nil {
			return err
		}
		if i > 0 {
			record.WriteByte(format.Separator)
		}
		if !strings.ContainsAny(text, special) {
			record.WriteString(text)
			continue
		}
		record.WriteByte(format.Enclosure)
		// PHP leaves an enclosure undoubled when it follows the escape byte.
		escaped := false
		for j := range len(text) {
			switch c := text[j]; {
			case c == format.Escape:
				escaped = true
			case !escaped && c == format.Enclosure:
				record.WriteByte(format.Enclosure)
			default:
				escaped = false
			}
			record.WriteByte(text[j])
		}
		record.WriteByte(format.Enclosure)
	}
	_, err := w.WriteString(record.String() + format.EOL)
	return err
}

func fieldText(field any) (string, error) {
	switch v := field.(type) {
	case nil:
		return "", nil
	case string:
		return v, nil
	case []byte:
		return string(v), nil
	case time.Time:
		return v.Format(time.DateTime), nil
	}
	v := reflect.ValueOf(field)
	if v.Kind() == reflect.Pointer && v.IsNil() {
		return "", nil
	}
	switch v := field.(type) {
	case driver.Valuer:
		value, err := v.Value()
		if err != nil {
			return "", err
		}
		return fieldText(value)
	case fmt.Stringer:
		return v.String(), nil
	}
	switch v.Kind() {
	case reflect.Pointer:
		return fieldText(v.Elem().Interface())
	case reflect.String:
		return v.String(), nil
	case reflect.Bool:
		if v.Bool() {
			return "1", nil
		}
		return "", nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(v.Int(), 10), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return strconv.FormatUint(v.Uint(), 10), nil
	case reflect.Float32, reflect.Float64:
		return strconv.FormatFloat(v.Float(), 'f', -1, v.Type().Bits()), nil
	}
	return "", fmt.Errorf("sqlloader: cannot write a %T field", field)
}

// CSVHeaders reads the first record of a CSV file.
func CSVHeaders(path string) ([]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return readHeaders(bufio.NewReader(file))
}

// readHeaders follows PHP's fgetcsv, then drops line breaks inside headers.
func readHeaders(r *bufio.Reader) ([]string, error) {
	record := ""
	// A quoted header can continue on the next line.
	for quoted := false; ; {
		line, err := r.ReadString('\n')
		if err != nil && err != io.EOF {
			return nil, err
		}
		record += line
		escaped := false
		for i := range len(line) {
			switch c := line[i]; {
			case c == '"' && !escaped:
				quoted = !quoted
			case c == '\\' && quoted && !escaped:
				escaped = true
				continue
			}
			escaped = false
		}
		if !quoted || err == io.EOF {
			break
		}
	}
	if record == "" {
		return nil, nil
	}
	record = strings.TrimSuffix(strings.TrimSuffix(record, "\n"), "\r")
	headers := []string{}
	for {
		var field strings.Builder
		if trimmed := strings.TrimLeft(record, " \t"); strings.HasPrefix(trimmed, `"`) {
			record = trimmed[1:]
			for i := 0; ; i++ {
				if i >= len(record) {
					record = ""
					break
				}
				if record[i] == '\\' && i+1 < len(record) {
					field.WriteByte(record[i])
					i++
				} else if record[i] == '"' {
					if i+1 >= len(record) || record[i+1] != '"' {
						record = record[i+1:]
						break
					}
					i++
				}
				field.WriteByte(record[i])
			}
		}
		rest, next, more := strings.Cut(record, ",")
		field.WriteString(rest)
		headers = append(headers, strings.NewReplacer("\r", "", "\n", "").Replace(field.String()))
		if !more {
			return headers, nil
		}
		record = next
	}
}
