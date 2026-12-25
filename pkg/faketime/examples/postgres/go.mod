// A module of its own, so that faketime does not depend on a database driver.
module github.com/bkaznowski/epochd/pkg/faketime/examples/postgres

go 1.26.0

require (
	github.com/bkaznowski/epochd/pkg/faketime v0.20.0
	github.com/lib/pq v1.12.3
)

require (
	github.com/bkaznowski/epochd v0.20.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
)

replace (
	github.com/bkaznowski/epochd => ../../../..
	github.com/bkaznowski/epochd/pkg/faketime => ../..
)
