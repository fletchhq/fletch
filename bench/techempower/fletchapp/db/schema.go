// Package db is the Nock schema of the TFB tables.
package db

import "github.com/fletchhq/fletch/nock/schema"

var Tables = []*schema.TableDef{
	schema.Table("world",
		schema.Col("id").Int().PrimaryKey(),
		schema.Col("randomnumber").Int().NotNull().Default("0"),
	),
	schema.Table("cached_world",
		schema.Col("id").Int().PrimaryKey(),
		schema.Col("randomnumber").Int().NotNull().Default("0"),
	),
	schema.Table("fortune",
		schema.Col("id").Int().PrimaryKey(),
		schema.Col("message").VarChar(2048).NotNull(),
	),
}
