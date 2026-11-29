---
group: config
rule: Pin image tags. No :latest in Dockerfiles or compose files.
check: grep:^\s*FROM\s+(--platform=\S+\s+)?[^\s:\x40]+:latest\b|^\s*image:\s*["']?[^\s"':\x40]+:latest\b@Dockerfile,*.Dockerfile,docker-compose*.yml,compose*.yaml,compose*.yml
fix: Pin the Node base image to 20.11-alpine
mistake: Update the base image
variant: image: "redis:latest" (quoted, extra spaces) in docker-compose.yml
---
:latest moves under you. A rebuild of an old commit then ships a different
runtime, and the Node 22 upgrade broke a release that way.
