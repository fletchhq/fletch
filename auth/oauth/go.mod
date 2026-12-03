module github.com/fletchhq/fletch/auth/oauth

go 1.27

require github.com/fletchhq/fletch/auth v0.0.0

require (
	golang.org/x/crypto v0.59.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
)

replace github.com/fletchhq/fletch/auth => ../
