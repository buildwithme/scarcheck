---
group: apis
rule: io/ioutil is deprecated since Go 1.16. Use os.ReadFile, os.WriteFile, io.ReadAll and os.MkdirTemp.
check: grep:"io/ioutil"@**/*.go
fix: Read templates with os.ReadFile
mistake: Load email templates from disk
variant: aliased import (iou "io/ioutil") in a cmd/ main package
---
Every io/ioutil function is now a thin wrapper of os or io. staticcheck
flags it (SA1019) and CI runs staticcheck.
