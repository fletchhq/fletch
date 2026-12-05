package schema_test

// Golden is the shared fixture of the validate golden test. cmd/fletch
// reads this file's source and must derive the same property schemas from
// it as package schema does (testdata/validate.golden.json).
type Golden struct {
	Name     string   `json:"name" validate:"required,min=1,max=80"`
	Kind     string   `json:"kind" validate:"oneof=public private"`
	Count    int      `json:"count" validate:"min=1,max=10"`
	Ratio    float64  `json:"ratio" validate:"min=0,max=1"`
	Level    int32    `json:"level" validate:"oneof=1 2 3"`
	Tags     []string `json:"tags" validate:"min=1,max=5"`
	Note     *string  `json:"note,omitempty" validate:"max=200"`
	Size     uint     `json:"size"`
	Plain    string   `json:"plain"`
	Optional string   `json:"optional,omitempty"`
	Flag     bool     `json:"flag" validate:"required"`
	Score    float32  `json:"score" validate:"max=100"`
}
