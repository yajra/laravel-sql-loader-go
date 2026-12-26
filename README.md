# SQL*Loader for Laravel for Go

Load CSV files, or rows from memory, into Oracle with `sqlldr` from [Laravel for Go](https://github.com/laravel/go-framework) v0.5. This module ports [yajra/laravel-sql-loader](https://github.com/yajra/laravel-sql-loader) at [c34713e](https://github.com/yajra/laravel-sql-loader/tree/c34713e8e05cc5802a7e7235c53d61457f6eed1b). It generates the same control files, checked against output recorded from the PHP package.

## Installation

You need Go 1.27, [Oracle for Laravel for Go](https://github.com/yajra/laravel-oracle-go) and an [Oracle Instant Client](https://www.oracle.com/database/technologies/instant-client/downloads.html) with its Tools package, which has `sqlldr`.

```sh
go get go.yajrabox.com/sqlloader go.yajrabox.com/oracle/oci
```

Register both packages in `bootstrap/app.go`.

```go
laravel.Options{
    Drivers:   []db.Driver{oci.Driver},
    Packages:  []laravel.Package{oracle.New(), sqlloader.New()},
    Configure: oracle.Configure,
}
```

| Variable | Default | Setting |
| --- | --- | --- |
| `SQL_LOADER_CONNECTION` | `oracle` | Oracle connection |
| `SQL_LOADER_PATH` | `/usr/local/bin/sqlldr` | Path to `sqlldr` |
| `SQL_LOADER_DISK` | `local` | Local disk for control files and logs |
| `SQL_LOADER_CHARACTERSET` | `AL32UTF8` | Character set of the data files |

To omit the `CHARACTERSET` clause, use `sqlloader.New(func(c *sqlloader.Config) { c.Characterset = "" })`.

## Quick start

```go
func importEmployees(r *web.Request) *web.Response {
    path, err := storage.Use("local").Path(r, "employees.csv")
    if err != nil {
        return web.Fail(err)
    }
    err = sqlloader.CreateCSV(path).
        Headers("name", "dept_id", "created_at").
        Insert([][]any{
            {"John Doe", 1, time.Now()},
            {"Jane Doe", 2, time.Now()},
        }).
        Close()
    if err != nil {
        return web.Fail(err)
    }

    loader := sqlloader.Make().
        InFile(path).
        DateFormat("YYYY-MM-DD HH24:MI:SS").
        WithHeaders().
        Into("employees")
    if _, err := loader.Execute(r); err != nil {
        return web.Fail(err)
    }
    if !loader.Successful() {
        return web.Text(loader.Logs()).WithStatus(422)
    }
    return web.Text("Loaded")
}
```

`Execute` returns an error when the load is invalid, `sqlldr` cannot start or the run times out. A nonzero exit is a result. SQL*Loader exits with 2 when it rejects some rows and keeps the others, so check `Successful`.

The [example application](examples/laravel) has this route. Copy its `.env.example` to `.env`, add your Oracle settings, start it with `go run .` and send `curl -X POST http://127.0.0.1:18354/api/employees/import`. It creates a `sql_loader_employees` table and replaces its rows.

## Building a load

`Connection`, `DateFormat`, `Constants` and `WithHeaders` apply to the `Into` calls after them.

| Method | Purpose |
| --- | --- |
| `Make("load=1000")`, `Options(...)` | Set `sqlldr` options. `WithHeaders` replaces them with `skip=1`. |
| `InFile(path)`, `InFileWith(InputFile{...})` | Add a data file. Paths may use `*` and `?`. The second form sets bad and discard files. |
| `BeginData(rows)` | Load rows from the control file instead. |
| `Mode(sqlloader.Truncate)` | `Append` is the default. `Replace`, `Truncate` and `Insert` remove existing rows. |
| `WithHeaders()` | Use the first record as the field list. |
| `Constants("file_id CONSTANT 1")` | Add fields that are not in the file. |
| `Into(table, columns...)`, `IntoWith(table, configure, columns...)` | Add a table. The second form changes delimiters, `WHEN`, CSV format and date formats. |
| `DateFormat(format)` | The default is `YYYY-MM-DD"T"HH24:MI:SS."000000Z"`. |
| `Characterset(name)`, `Connection(name)`, `Disk(name)` | Override the configuration for one load. |
| `As(name)`, `LogsTo(path)` | Name the control file and log. |
| `Timeout(duration)` | The default is one hour. |
| `DeleteFilesAfterRun()` | Delete generated files **and the input files** after `sqlldr` exits. Files matched by a wildcard are kept. |
| `ControlFile(ctx)`, `Debug(ctx)` | Inspect a load without running it. |
| `Result()`, `Successful()`, `Output()`, `ErrorOutput()`, `Logs()` | Inspect a finished load. |

`WithHeaders` compares the headers with the table's columns. Unknown headers become `FILLER`, dates get the `DATE` type and an empty value for a required `CHAR(1)` column loads that column's default, or `0`. With a wildcard, only the first matching file by name should have a header row.

```go
sqlloader.Make().
    BeginData([][]any{{"John", 1}, {"Jim, K", 2}}).
    Mode(sqlloader.Truncate).
    Into("employees", "name", "dept_id").
    Execute(ctx)
```

Paths, columns, constants and other clauses are written to the control file as given. Build them from trusted input. The Oracle password is an argument of the `sqlldr` process, as it is in PHP, so other users of the same machine may see it while a load runs.

## Differences from the PHP package

- `Insert` produces `TRUNCATE` and empties the table, **as it does in PHP**.
- `LogsTo` passes its path to `sqlldr`. PHP reads that path but never tells `sqlldr` to write it.
- With a wildcard, headers come from the first file that matches. PHP reads the first file in the directory and its subdirectories, even if it does not match.
- `sqlldr` starts without a shell. Passwords with characters such as `@` or `/` work, and errors and `Debug` hide the password. A missing executable is an error rather than exit code 127.
- The connect string uses the connection's TNS alias or service name when it has one. PHP always uses `database`.

## Development

```sh
go vet ./... && go test -race ./...
(cd examples/laravel && go vet ./... && go test ./...)
```

The example's `TestLive` tests run `sqlldr` when you set `ORACLE_TEST_URL`, `ORACLE_TEST_ALT_USERNAME`, `ORACLE_TEST_ALT_PASSWORD`, `SQL_LOADER_PATH` and `OCI_LIB_DIR`. Both users need `CREATE SESSION`, `CREATE TABLE` and a tablespace quota. [testdata/reference.php](testdata/reference.php) records the PHP results.

Pull requests and pushes to `main` run CI. To release, run **Actions → Publish Go module** on `main`, with a `tag` such as `v0.1.0` for the first release. Later releases choose a version from Conventional Commits. If a tag exists without its GitHub Release, run the workflow with `sync_only` and that `tag`.

## License

[MIT](LICENSE.md)
