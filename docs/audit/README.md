# Audit reports

Each audit of this repo is one report in this folder. The report is committed, and the evidence stays local.
The `audit` skill sets the structure, naming and rules; it lives in `s3ntin3l8/ai-agent-skills`, under `plugins/audit`.

## This repo

- **Scope token:** `agent`, which covers the whole repository.
- **Capture:** code audits record their commands in the report. There is no visual capture for audits yet.

## Index

| Audit | Scope | Outcome |
|---|---|---|
| [2026-12-agent-code-health](2026-12-agent-code-health.md) | Ingest, queue, client, deletes, tray, settings, catalogs, CI | 2 P0, 5 P1, 19 P2, 24 P3 filed as issues; 4 security findings fixed |
