// Package sqlloader loads files into Oracle with SQL*Loader from Laravel for Go.
package sqlloader

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	laravel "go.laravel.com"
	"go.yajrabox.com/oracle"
)

// Config holds the application-level defaults. New applies overrides after
// reading the environment on each registration.
type Config struct {
	// Connection names the Oracle connection, from SQL_LOADER_CONNECTION.
	Connection string
	// Binary is the sqlldr executable, from SQL_LOADER_PATH.
	Binary string
	// Disk names the local disk that stores control files and logs, from
	// SQL_LOADER_DISK.
	Disk string
	// Characterset describes the data files, from SQL_LOADER_CHARACTERSET.
	// Clear it in New's callback to omit the clause. Laravel for Go treats an
	// empty environment variable as unset.
	Characterset string
}

// Package registers the SQL*Loader settings.
type Package struct{ configure []func(*Config) }

var _ laravel.Package = (*Package)(nil)

// New returns the package for laravel.Options.Packages. List it alongside
// oracle.New, which supplies the connections.
func New(configure ...func(*Config)) *Package {
	return &Package{configure: slices.Clone(configure)}
}

type service struct {
	Config
	// oracleDefault reports whether the application's unnamed default database
	// is Oracle, as with DATABASE_URL=oracle://...
	oracleDefault bool
}

// Register rebuilds the configuration for each application.
func (p *Package) Register(app *laravel.Registrar) error {
	env := app.Env()
	cfg := Config{
		Connection:   env.String("SQL_LOADER_CONNECTION", "oracle"),
		Binary:       env.String("SQL_LOADER_PATH", "/usr/local/bin/sqlldr"),
		Disk:         env.String("SQL_LOADER_DISK", "local"),
		Characterset: env.String("SQL_LOADER_CHARACTERSET", "AL32UTF8"),
	}
	for _, change := range p.configure {
		change(&cfg)
	}
	if cfg.Connection == "" || cfg.Binary == "" || cfg.Disk == "" {
		return errors.New("sqlloader: Connection, Binary and Disk are required")
	}
	scheme, _, _ := strings.Cut(app.Config().Database.Connection.URL, ":")
	app.Services(&service{Config: cfg, oracleDefault: strings.EqualFold(scheme, "oracle")})
	return nil
}

func from(ctx context.Context) *service { return laravel.ServicesOf[*service](ctx) }

// oracle selects a named Oracle connection for schema queries and credentials.
func (s *service) oracle(ctx context.Context, name string) (context.Context, *oracle.Service, error) {
	selected, conn, err := oracle.From(ctx).Connection(ctx, name)
	if err == nil {
		return selected, conn, nil
	}
	if name == s.Connection && s.oracleDefault {
		return ctx, oracle.From(ctx), nil
	}
	return ctx, nil, fmt.Errorf("sqlloader: connection [%s]: %w", name, err)
}

var simplePassword = regexp.MustCompile(`^[\pL\pN_$#.!*+=-]*$`)

// userID builds the SQL*Loader userid value. SQL*Loader splits it on slashes
// and at signs, so a password holding other punctuation is quoted.
func userID(c oracle.Config) string {
	password := c.Password
	if !simplePassword.MatchString(password) {
		password = `"` + password + `"`
	}
	return c.Username + "/" + password + "@" + connectString(c)
}

func connectString(c oracle.Config) string {
	if c.TNS != "" {
		return c.TNS
	}
	database := c.ServiceName
	if database == "" {
		database = c.Database
	}
	return fmt.Sprintf("%s:%d/%s", c.Host, c.Port, database)
}

// tableName applies the connection's prefixes and Oracle quoting.
func tableName(c oracle.Config, name string) (string, error) {
	query, _, err := c.Table(name).ToSQL()
	if err != nil {
		return "", fmt.Errorf("sqlloader: table [%s]: %w", name, err)
	}
	table, ok := strings.CutPrefix(query, "select * from ")
	if !ok {
		return "", fmt.Errorf("sqlloader: invalid table [%s]", name)
	}
	return table, nil
}
