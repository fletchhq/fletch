module github.com/fletchhq/fletch/config/aws

go 1.27

require (
	github.com/aws/aws-sdk-go-v2/service/secretsmanager v1.51.3
	github.com/aws/aws-sdk-go-v2/service/ssm v1.84.3
	github.com/fletchhq/fletch/config v0.0.0
)

require (
	github.com/aws/aws-sdk-go-v2 v1.49.0 // indirect
	github.com/aws/aws-sdk-go-v2/internal/configsources v1.5.15 // indirect
	github.com/aws/aws-sdk-go-v2/internal/endpoints/v2 v2.8.15 // indirect
	github.com/aws/smithy-go v1.28.11 // indirect
	gopkg.in/yaml.v3 v3.0.1 // indirect
)

replace github.com/fletchhq/fletch/config => ../
