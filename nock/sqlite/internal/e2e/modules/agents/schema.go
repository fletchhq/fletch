package agents

import "fletch.page/nock/schema"

var Tables = []*schema.TableDef{
	schema.Table("agents",
		schema.Col("id").BigInt().PrimaryKey(),
		schema.Col("email").VarChar(320).NotNull().Unique(),
		schema.Col("name").Text().NotNull(),
		schema.Col("active").Bool().NotNull().Default("TRUE"),
		schema.Timestamps(),
	),
}
