---
name: Bug report
about: Report a bug in Zond
title: "[bug] "
labels: bug
---

## Description

Briefly describe what happened and what you expected to happen.

## Steps to Reproduce

1. Open workspace...
2. Select environment / operation...
3. Click Send...

## Environment

- OS and version (e.g. macOS 15.2 arm64 / Ubuntu 24.04 x86_64):
- Zond version:
- Protocol (HTTP / unary gRPC / Reflection / OpenAPI):

## Application Logs

Open **Help → Open Log Folder** (`~/Library/Logs/Zond` on macOS or `~/.local/state/zond` on Linux) and attach the relevant excerpt from `zond.log` (Zond never writes secrets, tokens, or request bodies to logs, but please verify that internal hostnames are safe to share before posting).
