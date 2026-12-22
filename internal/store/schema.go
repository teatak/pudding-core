package store

import _ "embed"

// SchemaSQL 是 SQLite store 的 schema 契约。修改 schema.sql 时调用方会同步拿到
// 同一份建表语句,避免实现里复制 SQL。
//
//go:embed schema.sql
var baseSchemaSQL string

//go:embed external_agent_schema.sql
var ExternalAgentSchema string

//go:embed local_agent_schema.sql
var LocalAgentSchema string

//go:embed agy_conversations.sql
var AgyConversationSchema string

//go:embed turn_usage.sql
var TurnUsageSchema string

//go:embed turn_role_usage.sql
var TurnRoleUsageSchema string

//go:embed output_turns.sql
var OutputTurnsSchema string

var SchemaSQL = baseSchemaSQL + "\n" + ExternalAgentSchema + "\n" + LocalAgentSchema + "\n" + AgyConversationSchema + "\n" + TurnUsageSchema + "\n" + TurnRoleUsageSchema + "\n" + OutputTurnsSchema
