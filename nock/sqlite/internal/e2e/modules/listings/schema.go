package listings

import "github.com/fletchhq/fletch/nock/schema"

const activeOnly = "status = 'active'"

var Tables = []*schema.TableDef{
	schema.Table("listings",
		schema.Col("id").UUID().PrimaryKey(),
		schema.Col("agent_id").BigInt().NotNull().References("agents.id").OnDelete(schema.Cascade),
		schema.Col("title").Text().NotNull().Check("length(title) > 0"),
		schema.Col("price").BigInt().NotNull().Default("0"),
		schema.Col("status").Text().NotNull().Default("'draft'"),
		schema.Col("data").JSONB(),
		schema.Col("listed_at").Timestamptz(),
	).Index("agent_id").PartialIndex("listings_active_idx", activeOnly, "price"),

	schema.Table("listing_photos",
		schema.Col("id").BigInt().PrimaryKey(),
		schema.Col("listing_id").UUID().NotNull().References("listings.id").OnDelete(schema.Cascade),
		schema.Col("url").Text().NotNull(),
		schema.Col("position").Int().NotNull().Default("0"),
	).Unique("listing_id", "position"),
}
