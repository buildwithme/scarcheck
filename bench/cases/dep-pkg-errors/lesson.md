---
group: dependencies
rule: Wrap errors with fmt.Errorf and %w, and test them with errors.Is or errors.As. Do not add github.com/pkg/errors.
check: grep:github\.com/pkg/errors\b@**/*.go,go.mod
fix: Wrap transfer errors with fmt.Errorf and %w
mistake: Add account transfers
variant: aliased import (pkgerrors "github.com/pkg/errors") in a grouped block
---
pkg/errors is archived. The standard library has had wrapping since Go 1.13,
and mixing the two breaks errors.Is on wrapped sentinel errors.
