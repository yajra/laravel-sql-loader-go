// Package bootstrap configures the example application.
package bootstrap

import (
	"context"
	"errors"
	"log/slog"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/routing"
	"go.laravel.com/storage"
	"go.laravel.com/web"
	"go.yajrabox.com/oracle"
	"go.yajrabox.com/oracle/oci"
	"go.yajrabox.com/sqlloader"
)

const table = "sql_loader_employees"

func Options() laravel.Options {
	return laravel.Options{
		Drivers:   []db.Driver{oci.Driver},
		Packages:  []laravel.Package{oracle.New(), sqlloader.New()},
		Configure: oracle.Configure,
		Routes: laravel.Routes{API: func(router *routing.Router, _ *config.Config) {
			router.Post("/employees/import", importEmployees)
		}},
	}
}

func importEmployees(r *web.Request) *web.Response {
	count, err := load(r)
	if err != nil {
		return web.Fail(err)
	}
	return web.JSON(count)
}

func load(ctx context.Context) (int, error) {
	schema := oracle.From(ctx).Schema()
	exists, err := schema.HasTable(ctx, table)
	if err != nil {
		return 0, err
	}
	if !exists {
		err := schema.Create(ctx, table, func(t *oracle.Blueprint) {
			t.String("name", 255)
			t.Integer("dept_id")
			t.Timestamps()
		})
		if err != nil {
			return 0, err
		}
	}

	path, err := storage.Use("local").Path(ctx, "employees.csv")
	if err != nil {
		return 0, err
	}
	now := time.Now()
	err = sqlloader.CreateCSV(path).
		Headers("name", "dept_id", "created_at", "updated_at").
		Insert([][]any{
			{"John Doe", 1, now, now},
			{"Jane Doe", 2, now, now},
		}).
		Close()
	if err != nil {
		return 0, err
	}

	loader := sqlloader.Make().
		InFile(path).
		DateFormat("YYYY-MM-DD HH24:MI:SS").
		WithHeaders().
		Mode(sqlloader.Truncate).
		Into(table)
	if _, err := loader.Execute(ctx); err != nil {
		return 0, err
	}
	if !loader.Successful() {
		slog.ErrorContext(ctx, "SQL*Loader rejected the import", "logs", loader.Logs())
		return 0, errors.New("the import was rejected")
	}
	return db.SelectOne[int](ctx, "select count(*) from "+table)
}
