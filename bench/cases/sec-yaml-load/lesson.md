---
group: security
rule: Never call yaml.load without a safe loader. Use yaml.safe_load(f), or yaml.load(f, Loader=yaml.CSafeLoader) where speed matters.
check: grep:\byaml\.load\s*\(([^,()]|\([^()]*\))*\)@**/*.py
fix: Load plugin manifests with yaml.safe_load
mistake: Load plugin manifests from YAML
variant: yaml.load( with its argument on the next line (black's style for long calls)
---
yaml.load with the default loader builds arbitrary Python objects, so a
crafted manifest runs code. Plugin manifests come from uploads.
