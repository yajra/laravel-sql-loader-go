package bootstrap_test

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"example.com/employees/bootstrap"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/laraveltest"
	"go.yajrabox.com/oracle"
	"go.yajrabox.com/sqlloader"
)

// live needs Oracle and SQL*Loader. The ALT user's password should hold
// punctuation such as an at sign.
func live(t *testing.T) *laraveltest.Client {
	t.Helper()
	raw := os.Getenv("ORACLE_TEST_URL")
	if raw == "" {
		t.Skip("set ORACLE_TEST_URL, ORACLE_TEST_ALT_USERNAME, ORACLE_TEST_ALT_PASSWORD and SQL_LOADER_PATH")
	}
	backup, err := url.Parse(raw)
	if err != nil {
		t.Fatal("invalid ORACLE_TEST_URL")
	}
	backup.User = url.UserPassword(os.Getenv("ORACLE_TEST_ALT_USERNAME"), os.Getenv("ORACLE_TEST_ALT_PASSWORD"))
	options := bootstrap.Options()
	// DATABASE_URL leaves the default connection without the name "oracle".
	options.Env = config.NewEnv(map[string]string{
		"APP_ENV": "testing", "DATABASE_URL": raw, "OCI_LIB_DIR": os.Getenv("OCI_LIB_DIR"),
		"SQL_LOADER_PATH": os.Getenv("SQL_LOADER_PATH"),
		"CACHE_STORE":     "memory", "SESSION_DRIVER": "memory", "QUEUE_CONNECTION": "sync",
	})
	options.Configure = func(cfg *config.Config, _ *config.Env) {
		cfg.Database.Connections = map[string]config.Connection{"backup": {URL: backup.String()}}
	}
	return laraveltest.New(t, options, laraveltest.FakeDisk("local"))
}

func TestLiveImportRoute(t *testing.T) {
	client := live(t)
	for range 2 {
		client.PostJSON("/api/employees/import", nil).AssertOK().AssertExactJSON(2)
	}
}

type row struct {
	Name     string
	DeptID   int
	IsActive string
	Created  *string
	Source   *string
}

func must(t *testing.T, ctx context.Context, statement string) {
	t.Helper()
	if _, err := db.Unprepared(ctx, statement); err != nil {
		t.Fatal(err)
	}
}

func TestLiveLoads(t *testing.T) {
	client := live(t)
	ctx := client.Context()
	backup, _, err := oracle.From(ctx).Connection(ctx, "backup")
	if err != nil {
		t.Fatal(err)
	}
	for _, ctx := range []context.Context{ctx, backup} {
		must(t, ctx, "begin execute immediate 'drop table go_loads'; exception when others then if sqlcode != -942 then raise; end if; end;")
		must(t, ctx, `create table go_loads (name varchar2(255) not null, dept_id number(10),
			is_active char(1) default '1' not null, created_at timestamp(0), source varchar2(20))`)
		t.Cleanup(func() { must(t, context.WithoutCancel(ctx), "drop table go_loads") })
	}
	const query = `select name, dept_id, is_active, to_char(created_at, 'YYYY-MM-DD HH24:MI:SS') as created, source
		from go_loads order by dept_id`
	rows := func() []row {
		t.Helper()
		got, err := db.Select[row](ctx, query)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	dir := t.TempDir()
	write := func(name, contents string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	// Defaults for empty booleans, FILLER, dates, Unicode and constants.
	one := filepath.Join(dir, "one.csv")
	err = sqlloader.CreateCSV(one).Headers("NAME", "phone", "dept_id", "is_active", "created_at").Insert([][]any{
		{`Zoë, "Z"`, "x", 1, nil, "2026-01-02 03:04:05"}, {"Two", "x", 2, "0", nil},
	}).Close()
	if err != nil {
		t.Fatal(err)
	}
	loader := sqlloader.Make().InFile(one).WithHeaders().DateFormat("YYYY-MM-DD HH24:MI:SS").
		Constants("source CONSTANT 'csv'").Into("go_loads")
	if _, err := loader.Execute(ctx); err != nil || !loader.Successful() {
		t.Fatal(err, loader.Output(), loader.Logs())
	}
	if !strings.Contains(loader.Logs(), "2 Rows successfully loaded") {
		t.Error(loader.Logs())
	}
	created, source := "2026-01-02 03:04:05", "csv"
	want := []row{{`Zoë, "Z"`, 1, "1", &created, &source}, {"Two", 2, "0", nil, &source}}
	if got := rows(); !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v", got)
	}

	// A rejected row exits with 2 and keeps the good row. The data files stay.
	bad := write("bad.csv", "Three,3\nBad,abc\n")
	loader = sqlloader.Make().InFileWith(sqlloader.InputFile{Path: bad, BadFile: bad + ".bad"}).
		Into("go_loads", "name", "dept_id").DeleteFilesAfterRun()
	result, err := loader.Execute(ctx)
	if err != nil || result.ExitCode != 2 || loader.Successful() || !strings.Contains(loader.Logs(), "ORA-01722") {
		t.Fatal(err, result, loader.Logs())
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "bad*")); len(left) != 2 || len(rows()) != 3 {
		t.Error(left, rows())
	}

	// Insert fails when the table has rows and keeps them.
	kept := write("kept.csv", "Four,4\n")
	loader = sqlloader.Make().Mode(sqlloader.Insert).InFile(kept).Into("go_loads", "name", "dept_id").DeleteFilesAfterRun()
	if _, err := loader.Execute(ctx); err != nil || loader.Successful() || !strings.Contains(loader.Logs()+loader.Output()+loader.ErrorOutput(), "SQL*Loader-601") {
		t.Fatal(err, loader.Output(), loader.Logs())
	}
	if _, err := os.Stat(kept); err != nil || len(rows()) != 3 {
		t.Error(err, rows())
	}

	// Truncate replaces them. Rows can come from the control file.
	loader = sqlloader.Make().Mode(sqlloader.Truncate).BeginData([][]any{{"Jim, K", 4}, {"Joe", 5}}).
		Into("go_loads", "name", "dept_id")
	if _, err := loader.Execute(ctx); err != nil || !loader.Successful() {
		t.Fatal(err, loader.Output(), loader.Logs())
	}
	if got := rows(); len(got) != 2 || got[0].Name != "Jim, K" || got[1].Name != "Joe" {
		t.Errorf("%+v", got)
	}

	// Insert loads into an empty table. The first of
	// several files has the headers, the other connection's password needs
	// quoting and so does the log path.
	logs := filepath.Join(dir, `my \ "it's" \"logs`)
	if err := os.Mkdir(logs, 0o700); err != nil {
		t.Fatal(err)
	}
	write("part-1.csv", "name,dept_id\nA,1\n")
	write("part-2.csv", "B,2\n")
	loader = sqlloader.Make().Connection("backup").Mode(sqlloader.Insert).InFile(filepath.Join(dir, "part-*.csv")).WithHeaders().
		LogsTo(filepath.Join(logs, "load")).Into("go_loads")
	if _, err := loader.Execute(ctx); err != nil || !loader.Successful() {
		t.Fatal(err, loader.Output(), loader.Logs())
	}
	if _, err := os.Stat(filepath.Join(logs, "load.log")); err != nil {
		t.Error(err)
	}
	if n, err := db.SelectOne[int](backup, "select count(*) from go_loads"); err != nil || n != 2 {
		t.Error(n, err, loader.Logs())
	}
	if len(rows()) != 2 {
		t.Error("loaded into the wrong connection")
	}
}
