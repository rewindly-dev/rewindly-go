module github.com/rewindly-dev/rewindly-go/example

go 1.25.0

require (
	github.com/go-sql-driver/mysql v1.11.0
	github.com/rewindly-dev/rewindly-go v0.0.0
)

require filippo.io/edwards25519 v1.2.0 // indirect

replace github.com/rewindly-dev/rewindly-go => ../
