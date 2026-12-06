package database

import "fletch.page/nock/schema"

var Tables = []*schema.TableDef{
	schema.Table("settings",
		schema.Col("key").Text().PrimaryKey(),
		schema.Col("value").Text().NotNull(),
		schema.Col("agent_id").BigInt().References("agents.id").OnDelete(schema.SetNull),
	),
}
