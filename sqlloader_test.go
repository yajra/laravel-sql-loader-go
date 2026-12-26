package sqlloader

import (
	"bufio"
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/laraveltest"
	"go.laravel.com/process"
	"go.laravel.com/processtest"
	"go.laravel.com/storage"
	"go.yajrabox.com/oracle"
)

type reference struct {
	Columns []struct {
		Name, Type string
		Nullable   bool
		Default    *string
		Length     int
	}
	Loaders map[string]struct{ Control, Command string }
	CSV     string
	Headers []struct {
		Content string
		Headers []string
	}
}

func php(t *testing.T) (ref reference) {
	t.Helper()
	contents, err := os.ReadFile("testdata/php.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(contents, &ref); err != nil {
		t.Fatal(err)
	}
	return ref
}

type offlineConnector struct{}

func (offlineConnector) Connect(context.Context) (driver.Conn, error) {
	return nil, errors.New("offline")
}
func (offlineConnector) Driver() driver.Driver { return nil }

// newClient installs Oracle connections that fail when something opens them.
func newClient(t *testing.T, configure ...func(*Config)) *laraveltest.Client {
	t.Helper()
	offline := oracle.NewDriver(func(oracle.Config) (driver.Connector, error) {
		return offlineConnector{}, nil
	})
	return laraveltest.New(t, laravel.Options{
		Drivers:  []db.Driver{offline},
		Packages: []laravel.Package{oracle.New(), New(configure...)},
		Configure: func(cfg *config.Config, _ *config.Env) {
			cfg.Database.Default = "oracle"
			cfg.Database.Connection = config.Connection{URL: "oracle://app:secret@db.test:1521/XE"}
			cfg.Database.Connections = map[string]config.Connection{
				"oracle": cfg.Database.Connection,
				"backup": {URL: "oracle://backup:secret@db.test:1521/XE"},
				"prefix": {URL: "oracle://app:p%40s%27s@db.test:1521/XE?prefix=t_&schema_prefix=sales"},
				"tns":    {URL: "oracle://app:secret@?tns=SALES"},
			}
		},
	}, laraveltest.FakeDisk("local"), laraveltest.Env(map[string]string{
		"SQL_LOADER_CONNECTION": "oracle", "SQL_LOADER_PATH": "/usr/local/bin/sqlldr",
		"SQL_LOADER_DISK": "local", "SQL_LOADER_CHARACTERSET": "AL32UTF8",
	}))
}

func (l *Loader) withColumns(ref reference) *Loader {
	l.columns = func(context.Context, *oracle.Service, string) ([]oracle.ColumnInfo, error) {
		columns := make([]oracle.ColumnInfo, len(ref.Columns))
		for i, c := range ref.Columns {
			columns[i] = oracle.ColumnInfo{TypeName: c.Type, Length: c.Length}
			columns[i].Name, columns[i].Nullable, columns[i].Default = c.Name, c.Nullable, c.Default
		}
		return columns, nil
	}
	return l
}

func TestMatchesPHPControlFilesAndCommands(t *testing.T) {
	ref := php(t)
	work := t.TempDir()
	every := filepath.Join(work, "every.csv")
	header := "ID,Name,is_active,IS_ADMIN,flag,code,born,created_at,updated_at,zoned_at,\"odd col\"\n"
	if err := os.WriteFile(every, []byte(header), 0o600); err != nil {
		t.Fatal(err)
	}
	const data = "testdata/data"
	cases := map[string]*Loader{
		"basic": Make("skip=1", "load=2").InFile(data+"/users.dat").Into("users", "id", "name", "email"),
		"files": Make().InFileWith(InputFile{Path: data + "/users.dat", BadFile: "users.bad", DiscardFile: "users.dis", DiscardMax: "1", OSFileProcClause: "fix 80"}).
			InFile(data+"/roles.dat").Into("users", "id").Into("app.roles", "name", "slug"),
		"begin data": Make().Mode(Truncate).BeginData([][]any{
			{"John", 1}, {"Jim, K", 2}, {`a"b`, nil}, {"x y", true}, {`back\slash`, false}, {`q\"x"y`, 1.5}, {"line\nbreak", "tab\t"}, {"", "é"},
		}).Into("users", "name", "id"),
		"headers":  Make("load=2").InFile(every).WithHeaders().Into("users"),
		"wildcard": Make().InFile(data + "/wildcard/*.dat").WithHeaders().Into("users"),
		"constants": Make().InFile(data+"/users.dat").WithHeaders().DateFormat("YYYY-MM-DD").
			Constants("created_by CONSTANT 1", `updated_at EXPRESSION "current_timestamp(3)"`).Into("users"),
		"insert":  Make().Mode(Insert).Characterset("WE8ISO8859P1").InFile("*").Into("users", "id"),
		"replace": Make().Mode(Replace).Characterset("").InFile("*").Into("users"),
		"table options": Make().InFile("*").IntoWith("users", func(t *Table) {
			*t = Table{Name: t.Name, Columns: t.Columns, FormatOptions: []string{`DATE FORMAT "YYYY"`}, When: "id > '0'", CSV: true, WithoutEmbedded: true}
		}, "id").IntoWith("users", func(t *Table) {
			t.TerminatedBy, t.EnclosedBy, t.CSV = "|", "", true
		}, "id").IntoWith("users", func(t *Table) { t.TerminatedBy, t.EnclosedBy = "", "" }, "id"),
		"backup": Make().Connection("backup").InFile("*").Into("users", "id"),
	}
	if len(cases) != len(ref.Loaders) {
		t.Fatalf("%d cases, PHP recorded %d", len(cases), len(ref.Loaders))
	}
	for name, loader := range cases {
		t.Run(name, func(t *testing.T) {
			client := newClient(t)
			processes := processtest.New(client)
			ctx := client.Context()
			if _, err := loader.withColumns(ref).As("load").Execute(ctx); err != nil {
				t.Fatal(err)
			}
			root, err := storage.Use("local").Path(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			clean := strings.NewReplacer(root, "{work}/disk", work, "{work}", data, "{data}").Replace
			written, err := storage.Use("local").Get(ctx, "load.ctl")
			if err != nil {
				t.Fatal(err)
			}
			want := ref.Loaders[name]
			if got := clean(string(written)); got != want.Control {
				t.Errorf("control file\n%s\nwant\n%s", got, want.Control)
			}
			cmd := processes.Ran()[0]
			if got := clean(strings.Join(append([]string{cmd.Program}, cmd.Args...), " ")); got != want.Command {
				t.Errorf("command %s\nwant %s", got, want.Command)
			}
			if cmd.Timeout != time.Hour {
				t.Errorf("timeout %s", cmd.Timeout)
			}
		})
	}
}

func TestMatchesPHPCSV(t *testing.T) {
	ref := php(t)
	path := filepath.Join(t.TempDir(), "new", "out.csv")
	err := CreateCSV(path).Headers("id", "full name").Headers("ignored").Insert([][]any{
		{1, "John Doe"}, {2, `Jane" Doe`}, {3, nil}, {4, `a\"b"c`}, {5, "cr\rlf\n"}, {6, " lead"}, {7, 0.1}, {8, "plain"},
	}).Close()
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != ref.CSV {
		t.Errorf("got %q\nwant %q", got, ref.CSV)
	}
	for _, c := range ref.Headers {
		got, err := readHeaders(bufio.NewReader(strings.NewReader(c.Content)))
		if err != nil || len(got) != len(c.Headers) || len(got) > 0 && !reflect.DeepEqual(got, c.Headers) {
			t.Errorf("headers of %q: got %q, %v, want %q", c.Content, got, err, c.Headers)
		}
	}
}

type status string

func TestCSVValuesAndErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.csv")
	name := "Ada"
	var missing *string
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	csv := CreateCSV(path).Append(&name, missing, at, []byte("raw"), status("new"), uint8(7), 1e20)
	csv.AppendWith(CSVFormat{Separator: ';', EOL: "\r\n"}, "a;b", "c,d")
	if got, err := csv.Get(); err != nil || got != "Ada,,\"2026-01-02 03:04:05\",raw,new,7,100000000000000000000\n\"a;b\";c,d\r\n" {
		t.Fatalf("%q %v", got, err)
	}
	csv.Append([]int{1})
	if err := csv.Close(); err == nil || !strings.Contains(err.Error(), "cannot write a []int field") {
		t.Fatal(err)
	}
	if err := AppendCSV(path).Headers("skipped").Append("last").Close(); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); !strings.HasSuffix(string(got), "c,d\r\nlast\n") {
		t.Fatalf("%q", got)
	}
}

func TestInvalidLoadsStopBeforeSQLLoader(t *testing.T) {
	client := newClient(t)
	processes := processtest.New(client)
	for want, loader := range map[string]*Loader{
		"file [file.dat] does not exist": Make().InFile("file.dat").Into("users", "id"),
		"at least one table":             Make().InFile("*"),
		"an input file is required":      Make().Into("users", "id"),
		"WithHeaders needs an input":     Make().BeginData([][]any{{1}}).WithHeaders().Into("users"),
		"no file matches":                Make().InFile("testdata/none-*.csv").WithHeaders().Into("users"),
		"unknown mode [MERGE]":           Make().Mode("MERGE").InFile("*").Into("users", "id"),
		"connection [other]":             Make().Connection("other").InFile("*").Into("users", "id"),
		"columns of [users]: offline":    Make().InFile("testdata/data/users.dat").WithHeaders().Into("users"),
		"cannot write a []int":           Make().BeginData([][]any{{[]int{1}}}).Into("users", "id"),
	} {
		if _, err := loader.Execute(client.Context()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v, want %s", err, want)
		}
		if _, err := loader.Result(); !errors.Is(err, ErrNotExecuted) || loader.Successful() {
			t.Errorf("result after a failure: %v", err)
		}
	}
	processes.AssertNothingRan()
}

func TestConnectionsPrefixesAndPasswords(t *testing.T) {
	client := newClient(t, func(c *Config) { c.Binary, c.Characterset = "sqlldr", "" })
	processes := processtest.New(client)
	ctx := client.Context()
	loader := Make().Connection("prefix").InFile("*").Into("users", "id").Into("hr.users", "id")
	if _, err := loader.Execute(ctx); err != nil {
		t.Fatal(err)
	}
	control, _ := loader.ControlFile(ctx)
	for _, want := range []string{"LOAD DATA\n\nINFILE *", `INTO TABLE "SALES"."T_USERS"`, `INTO TABLE "HR"."T_USERS"`} {
		if !strings.Contains(control, want) {
			t.Errorf("missing %s in\n%s", want, control)
		}
	}
	if _, err := Make().Connection("tns").InFile("*").Into("users", "id").Execute(ctx); err != nil {
		t.Fatal(err)
	}
	ran := processes.Ran()
	if got := ran[0].Args[0]; got != `userid=app/"p@s's"@db.test:1521/XE` {
		t.Error(got)
	}
	if got := ran[1].Args[0]; got != "userid=app/secret@SALES" {
		t.Error(got)
	}
	debug, err := loader.Debug(ctx)
	if err != nil || strings.Contains(debug, "p@s's") || !strings.Contains(debug, "sqlldr userid=app/***@db.test:1521/XE control=") || !strings.Contains(debug, "Exit Code: 0") {
		t.Errorf("%v %s", err, debug)
	}
}

func TestProcessErrorsHideThePassword(t *testing.T) {
	client := newClient(t)
	processtest.New(client).Respond("*", processtest.TimedOut(processtest.Result{}))
	for _, connection := range []string{"oracle", "prefix"} {
		input := filepath.Join(t.TempDir(), "in.csv")
		if err := os.WriteFile(input, []byte("1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Make().Connection(connection).InFile(input).Into("users", "id").DeleteFilesAfterRun().Execute(client.Context())
		var timeout *process.TimeoutError
		if !errors.As(err, &timeout) || !strings.Contains(err.Error(), "/***@") || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "p@s") {
			t.Errorf("%v", err)
		}
		if _, err := os.Stat(input); err != nil {
			t.Error("a timed out load deleted its input", err)
		}
	}
}

func TestDeletesFilesAfterRun(t *testing.T) {
	t.Run("success", func(t *testing.T) { deletesFiles(t, 0, "part-1.csv") })
	t.Run("failure", func(t *testing.T) { deletesFiles(t, 1, "in.bad", "in.csv", "in.dis", "part-1.csv") })
	t.Run("rejected rows", func(t *testing.T) { deletesFiles(t, 2, "in.bad", "in.csv", "in.dis", "part-1.csv") })
}

func deletesFiles(t *testing.T, code int, want ...string) {
	client := newClient(t)
	dir := t.TempDir()
	log := filepath.Join(dir, "load.log")
	processtest.New(client).Respond("*", processtest.AnswerFunc(func(*process.Command) processtest.Answer {
		for _, name := range []string{"load.log", "in.bad", "in.dis"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
				t.Error(err)
			}
		}
		return processtest.Result{ExitCode: code, Output: "out", ErrorOutput: "err"}
	}))
	for _, name := range []string{"in.csv", "part-1.csv"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	loader := Make().
		InFileWith(InputFile{Path: filepath.Join(dir, "in.csv"), BadFile: filepath.Join(dir, "in.bad"), DiscardFile: filepath.Join(dir, "in.dis")}).
		InFile(filepath.Join(dir, "part-*.csv")).As("load").LogsTo(log).Into("users", "id").DeleteFilesAfterRun()
	if loader.Logs() != "No log file available" || loader.Output() != "No output available" || loader.ErrorOutput() != "No error output available" {
		t.Error("messages before the run differ from PHP")
	}
	result, err := loader.Execute(client.Context())
	if err != nil || result.ExitCode != code || loader.Successful() != (code == 0) {
		t.Fatal(result, err)
	}
	if loader.Logs() != "load.log" || loader.Output() != "out" || loader.ErrorOutput() != "err" {
		t.Error(loader.Logs(), loader.Output(), loader.ErrorOutput())
	}
	entries, _ := os.ReadDir(dir)
	var left []string
	for _, entry := range entries {
		left = append(left, entry.Name())
	}
	if !reflect.DeepEqual(left, want) {
		t.Errorf("left %q, want %q", left, want)
	}
	if exists, _ := storage.Use("local").Exists(client.Context(), "load.ctl"); exists {
		t.Error("control file remains")
	}
}

func TestQuotesPasswords(t *testing.T) {
	for password, want := range map[string]string{
		"": "", "Oracle_1$#": "Oracle_1$#", "123secret": `"123secret"`, "a=b": `"a=b"`, "p@s/s w'd": `"p@s/s w'd"`,
		`a\b`: `"a\b"`, `a\b\\`: `"a\b\\\\"`, `a\'b`: `"a\\'b"`, `"p@ss"`: `"p@ss"`,
	} {
		config := oracle.Config{Username: "app", Password: password, Host: "db.test", Port: 1521, ServiceName: "XE"}
		if got := userID(config); got != "app/"+want+"@db.test:1521/XE" {
			t.Errorf("%s: got %s", password, got)
		}
	}
}

func TestLogPaths(t *testing.T) {
	client := newClient(t)
	processes := processtest.New(client)
	for path, want := range map[string]string{
		"/tmp/v1.2/users": "/tmp/v1.2/users.log", "/tmp/users.txt": "/tmp/users.txt", "/tmp/users.": "/tmp/users.",
		"/tmp/my logs/a.log": "'/tmp/my logs/a.log'", "/tmp/it's.log": `"/tmp/it's.log"`, `/tmp/it's "q".log`: `"/tmp/it's ""q"".log"`, `/tmp/a\b.log`: `/tmp/a\\b.log`,
	} {
		loader := Make().InFile("*").LogsTo(path).Into("users", "id")
		for range 2 {
			if _, err := loader.Execute(client.Context()); err != nil {
				t.Fatal(err)
			}
			ran := processes.Ran()
			if got := ran[len(ran)-1].Args[2]; got != "log="+want {
				t.Errorf("%s: got %s, want log=%s", path, got, want)
			}
		}
	}
	loader := Make().InFile("*").LogsTo(os.DevNull).Into("users", "id").DeleteFilesAfterRun()
	if _, err := loader.Execute(client.Context()); err != nil || loader.Logs() != "No log file available" {
		t.Error(err, loader.Logs())
	}
	ran := processes.Ran()
	if got := ran[len(ran)-1].Args[2]; got != "log="+os.DevNull {
		t.Error(got)
	}
	if _, err := os.Stat(os.DevNull); err != nil {
		t.Error(err)
	}
}

func TestRejectsIncompleteConfig(t *testing.T) {
	_, err := laravel.New(laravel.Options{
		Env: config.NewEnv(map[string]string{"APP_KEY": "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}), Packages: []laravel.Package{New(func(c *Config) { c.Binary = "" })},
	})
	if err == nil || !strings.Contains(err.Error(), "Binary") {
		t.Fatal(err)
	}
}
