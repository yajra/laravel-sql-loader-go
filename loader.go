package sqlloader

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.laravel.com/process"
	"go.laravel.com/storage"
	"go.laravel.com/str"
	"go.yajrabox.com/oracle"
)

const defaultDateFormat = `YYYY-MM-DD"T"HH24:MI:SS."000000Z"`

// ErrNotExecuted is returned by Loader.Result before Execute finishes.
var ErrNotExecuted = errors.New("sqlloader: run Execute first")

// Loader builds and runs one SQL*Loader command. Its methods chain and keep
// the first error for Execute. Use a Loader from a single goroutine.
type Loader struct {
	options      []string
	files        []InputFile
	tables       []*target
	mode         Mode
	control      string
	log          string
	data         [][]any
	connection   string
	headers      []string
	constants    []string
	characterset *string
	disk         string
	dateFormat   string
	timeout      time.Duration
	deleteFiles  bool
	result       *process.Result
	logs         string
	err          error

	// columns replaces the schema query in tests.
	columns func(context.Context, *oracle.Service, string) ([]oracle.ColumnInfo, error)
}

// target is a table with the settings that applied when Into was called.
type target struct {
	Table
	connection string
	headers    []string
	constants  []string
	resolved   bool
}

// Make starts a load with optional SQL*Loader options such as "skip=1".
func Make(options ...string) *Loader {
	return &Loader{
		options: slices.Clone(options), mode: Append, dateFormat: defaultDateFormat, timeout: time.Hour,
		columns: func(ctx context.Context, conn *oracle.Service, table string) ([]oracle.ColumnInfo, error) {
			return conn.Schema().Columns(ctx, table)
		},
	}
}

func (l *Loader) fail(err error) *Loader {
	if l.err == nil {
		l.err = err
	}
	return l
}

// Options replaces the SQL*Loader options.
func (l *Loader) Options(options ...string) *Loader {
	l.options = slices.Clone(options)
	return l
}

// Mode sets the loading method.
func (l *Loader) Mode(mode Mode) *Loader {
	if !slices.Contains([]Mode{Insert, Append, Replace, Truncate}, mode) {
		return l.fail(fmt.Errorf("sqlloader: unknown mode [%s]", mode))
	}
	l.mode = mode
	return l
}

// Connection names the Oracle connection. Call it before Into.
func (l *Loader) Connection(name string) *Loader {
	l.connection = name
	return l
}

// Disk names the local disk for the control file and log.
func (l *Loader) Disk(name string) *Loader {
	l.disk = name
	return l
}

// As names the control file on the disk. The default is a random name. Loads
// that share a name must not run at the same time.
func (l *Loader) As(name string) *Loader {
	if !strings.HasSuffix(name, ".ctl") {
		name += ".ctl"
	}
	l.control = name
	return l
}

// LogsTo writes the SQL*Loader log to a filesystem path. The directory must
// exist. SQL*Loader adds .log to a file name without an extension.
func (l *Loader) LogsTo(path string) *Loader {
	if path != "" && path != os.DevNull && !strings.Contains(filepath.Base(path), ".") {
		path += ".log"
	}
	l.log = path
	return l
}

// Characterset describes the data files. An empty value omits the clause.
func (l *Loader) Characterset(name string) *Loader {
	l.characterset = &name
	return l
}

// DateFormat sets the format of dates in the data. Call it before Into.
func (l *Loader) DateFormat(format string) *Loader {
	l.dateFormat = format
	return l
}

// Constants adds fields such as "file_id CONSTANT 1" to the tables that follow.
func (l *Loader) Constants(fields ...string) *Loader {
	l.constants = slices.Clone(fields)
	return l
}

// Timeout limits the run. The default is an hour and zero removes the limit.
func (l *Loader) Timeout(limit time.Duration) *Loader {
	l.timeout = limit
	return l
}

// DeleteFilesAfterRun deletes the control file and log after SQL*Loader exits.
// If the load was successful, it also deletes the input files, bad files and
// discard files, except input files matched by a wildcard. Everything is kept
// when SQL*Loader cannot start or times out. Read the log with Logs.
func (l *Loader) DeleteFilesAfterRun() *Loader {
	l.deleteFiles = true
	return l
}

// InFile adds a data file. The path may use the wildcards * and ?.
func (l *Loader) InFile(path string) *Loader { return l.InFileWith(InputFile{Path: path}) }

// InFileWith adds a data file with its bad file, discard file and other clauses.
func (l *Loader) InFileWith(file InputFile) *Loader {
	if !wildcard(file.Path) {
		if _, err := os.Stat(file.Path); err != nil {
			return l.fail(fmt.Errorf("sqlloader: file [%s] does not exist: %w", file.Path, err))
		}
	}
	l.files = append(l.files, file)
	return l
}

// BeginData loads rows from the control file instead of data files. Rows take
// the same values as CSVFile.Append.
func (l *Loader) BeginData(rows [][]any) *Loader {
	l.files = []InputFile{{Path: "*"}}
	l.data = rows
	return l
}

// WithHeaders reads the field list for the tables that follow from the first
// record of the first file and replaces the options with "skip=1". With a
// wildcard, the first matching file by name supplies the headers.
func (l *Loader) WithHeaders() *Loader {
	l.Options("skip=1")
	if l.err != nil {
		return l
	}
	if len(l.files) == 0 || l.files[0].Path == "*" {
		return l.fail(errors.New("sqlloader: WithHeaders needs an input file"))
	}
	path := l.files[0].Path
	if wildcard(path) {
		// SQL*Loader gives only * and ? a meaning.
		matches, err := filepath.Glob(strings.NewReplacer(`\`, `\\`, `[`, `\[`).Replace(path))
		if err != nil {
			return l.fail(err)
		}
		matches = slices.DeleteFunc(matches, func(match string) bool { return !isFile(match) })
		if len(matches) == 0 {
			return l.fail(fmt.Errorf("sqlloader: no file matches [%s]", path))
		}
		path = slices.Min(matches)
	}
	headers, err := CSVHeaders(path)
	if err != nil {
		return l.fail(fmt.Errorf("sqlloader: headers of [%s]: %w", path, err))
	}
	l.headers = headers
	return l
}

func wildcard(path string) bool { return strings.ContainsAny(path, "*?") }

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// Into adds a table. Without columns, the fields come from WithHeaders.
func (l *Loader) Into(table string, columns ...string) *Loader {
	return l.IntoWith(table, nil, columns...)
}

// IntoWith adds a table and changes its defaults, which are comma-separated
// fields optionally enclosed by double quotes with trailing null columns.
func (l *Loader) IntoWith(table string, configure func(*Table), columns ...string) *Loader {
	t := &target{
		Table:      Table{Name: table, Columns: slices.Clone(columns), TerminatedBy: ",", EnclosedBy: `"`, Trailing: true},
		connection: l.connection, constants: l.constants,
	}
	if configure != nil {
		configure(&t.Table)
	}
	if len(t.Columns) == 0 {
		t.headers = l.headers
	}
	if len(t.FormatOptions) == 0 {
		for _, kind := range []string{"DATE FORMAT", "TIMESTAMP FORMAT", "TIMESTAMP WITH TIME ZONE", "TIMESTAMP WITH LOCAL TIME ZONE"} {
			t.FormatOptions = append(t.FormatOptions, kind+" '"+l.dateFormat+"'")
		}
	}
	l.tables = append(l.tables, t)
	return l
}

func (l *Loader) resolve(ctx context.Context, t *target) error {
	if t.resolved {
		return nil
	}
	s := from(ctx)
	ctx, conn, err := s.oracle(ctx, cmp.Or(t.connection, s.Connection))
	if err != nil {
		return err
	}
	fields := t.Columns
	if len(t.headers) > 0 {
		columns, err := l.columns(ctx, conn, t.Name)
		if err != nil {
			return fmt.Errorf("sqlloader: columns of [%s]: %w", t.Name, err)
		}
		fields = headerColumns(t.headers, columns)
	}
	name, err := tableName(conn.Config(), t.Name)
	if err != nil {
		return err
	}
	t.Name, t.Columns, t.resolved = name, slices.Concat(fields, t.constants), true
	return nil
}

// ControlFile returns the control file without running SQL*Loader. It queries
// the table's columns when the fields come from WithHeaders.
func (l *Loader) ControlFile(ctx context.Context) (string, error) {
	if l.err != nil {
		return "", l.err
	}
	tables := make([]Table, len(l.tables))
	for i, t := range l.tables {
		if err := l.resolve(ctx, t); err != nil {
			return "", err
		}
		tables[i] = t.Table
	}
	characterset := from(ctx).Characterset
	if l.characterset != nil {
		characterset = *l.characterset
	}
	return controlFile(l.options, characterset, l.files, l.mode, tables, l.data)
}

// command is a prepared SQL*Loader run.
type command struct {
	control string
	user    oracle.Config
	disk    *storage.Disk
	binary  string
	args    []string
}

func (l *Loader) prepare(ctx context.Context) (*command, error) {
	switch {
	case l.err != nil:
		return nil, l.err
	case len(l.tables) == 0:
		return nil, errors.New("sqlloader: at least one table is required")
	case len(l.files) == 0:
		return nil, errors.New("sqlloader: an input file is required")
	}
	control, err := l.ControlFile(ctx)
	if err != nil {
		return nil, err
	}
	s := from(ctx)
	_, conn, err := s.oracle(ctx, cmp.Or(l.connection, s.Connection))
	if err != nil {
		return nil, err
	}
	if l.control == "" {
		l.control = str.UUID() + ".ctl"
	}
	disk := storage.Use(cmp.Or(l.disk, s.Disk))
	path, err := disk.Path(ctx, l.control)
	if err != nil {
		return nil, fmt.Errorf("sqlloader: the control file needs a local disk: %w", err)
	}
	if l.log == "" {
		l.log = strings.TrimSuffix(path, ".ctl") + ".log"
	}
	return &command{
		control: control, user: conn.Config(), disk: disk, binary: s.Binary,
		args: []string{"userid=" + userID(conn.Config()), "control=" + quotePath(path), "log=" + quotePath(l.log)},
	}, nil
}

// Execute writes the control file and runs SQL*Loader. Like other processes, a
// nonzero exit is a result rather than an error. SQL*Loader exits with 2 when
// it rejects rows, so check Successful.
func (l *Loader) Execute(ctx context.Context) (*process.Result, error) {
	l.result, l.logs = nil, ""
	cmd, err := l.prepare(ctx)
	if err != nil {
		return nil, err
	}
	if err := cmd.disk.Put(ctx, l.control, []byte(cmd.control)); err != nil {
		return nil, err
	}
	// Relative data files resolve from here, as they did in InFile.
	dir, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	result, err := process.Timeout(l.timeout).Dir(dir).Run(ctx, cmd.binary, cmd.args...)
	if err != nil {
		return nil, &runError{err, cmd.user}
	}
	l.result = result
	if l.deleteFiles {
		l.logs = readLog(l.log)
		if err := errors.Join(l.deleteGenerated(), cmd.disk.Delete(ctx, l.control)); err != nil {
			return result, fmt.Errorf("sqlloader: deleting files: %w", err)
		}
	}
	return result, nil
}

// Debug describes the command, control file and any result, with the password
// hidden. It does not run SQL*Loader.
func (l *Loader) Debug(ctx context.Context) (string, error) {
	cmd, err := l.prepare(ctx)
	if err != nil {
		return "", err
	}
	line := strings.Join(append([]string{cmd.binary}, cmd.args...), " ")
	text := "Command:\n" + redact(line, cmd.user) + "\n\nControl File:\n" + cmd.control + "\n"
	if l.result != nil {
		text += fmt.Sprintf("Output:%s\n\nError Output:\n%s\nExit Code: %d\n\n", l.result.Output, l.result.ErrorOutput, l.result.ExitCode)
	}
	return text, nil
}

func (l *Loader) deleteGenerated() error {
	paths := []string{l.log}
	// Keep the data files when rows were not loaded or were rejected.
	if l.Successful() {
		for _, file := range l.files {
			if !wildcard(file.Path) {
				paths = append(paths, file.Path)
			}
			paths = append(paths, file.BadFile, file.DiscardFile)
		}
	}
	var failed error
	for _, path := range paths {
		if !isFile(path) {
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			failed = errors.Join(failed, err)
		}
	}
	return failed
}

// runError hides the password that process errors quote with the command.
type runError struct {
	err  error
	user oracle.Config
}

func (e *runError) Error() string { return "sqlloader: " + redact(e.err.Error(), e.user) }

func (e *runError) Unwrap() error { return e.err }

// redact hides the password in a command, however the shell quoting around it
// was written.
func redact(text string, user oracle.Config) string {
	before, after := "userid="+user.Username+"/", "@"+connectString(user)
	var b strings.Builder
	for {
		head, rest, ok := strings.Cut(text, before)
		if !ok {
			return b.String() + text
		}
		b.WriteString(head + before + "***")
		if _, tail, ok := strings.Cut(rest, after); ok {
			b.WriteString(after)
			text = tail
		} else {
			return b.String()
		}
	}
}

// Result returns the finished process, or ErrNotExecuted.
func (l *Loader) Result() (*process.Result, error) {
	if l.result == nil {
		return nil, ErrNotExecuted
	}
	return l.result, nil
}

// Successful reports whether SQL*Loader ran and loaded every row.
func (l *Loader) Successful() bool { return l.result != nil && l.result.ExitCode == 0 }

// Output returns SQL*Loader's standard output.
func (l *Loader) Output() string {
	if l.result == nil {
		return "No output available"
	}
	return l.result.Output
}

// ErrorOutput returns SQL*Loader's standard error.
func (l *Loader) ErrorOutput() string {
	if l.result == nil {
		return "No error output available"
	}
	return l.result.ErrorOutput
}

// Logs returns the SQL*Loader log.
func (l *Loader) Logs() string {
	if l.logs != "" {
		return l.logs
	}
	if logs := readLog(l.log); logs != "" {
		return logs
	}
	return "No log file available"
}

func readLog(path string) string {
	if !isFile(path) {
		return ""
	}
	contents, _ := os.ReadFile(path)
	return string(contents)
}
