package migrations

import _ "embed"

//go:embed 001_init.sql
var Initial string

//go:embed 002_ingestion.sql
var Ingestion string

//go:embed 003_user_prompts.sql
var UserPrompts string

//go:embed 004_async_ingestion.sql
var AsyncIngestion string

//go:embed 005_tasks.sql
var Tasks string
