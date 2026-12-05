package trino_platform

# ADR-118 §6 Platform OPA Policy enforcing:
# 1. Refusal of SECURITY DEFINER views by application principals.
# 2. Refusal of procedures, table procedures, table functions, and function creation for application principals.
# 3. Strict executor write/DDL boundaries (_staging tables/drops + CTAS/MERGE/DELETE on curated tables only).
# 4. Protection of _raw namespaces against writes by anyone except olake/maintenance.

default allow := false

user := object.get(object.get(object.get(input, "context", {}), "identity", {}), "user", "")

action := object.get(input, "action", {})

op := object.get(action, "operation", "")

maintenance_users := object.get(data.platform_config, "maintenance_users", ["maintenance"])

executor_users := object.get(data.platform_config, "executor_users", ["executor"])

reconciler_users := object.get(data.platform_config, "reconciler_users", ["reconciler"])

olake_users := object.get(data.platform_config, "olake_users", ["olake"])

is_maintenance if {
	user in maintenance_users
}

is_executor if {
	user in executor_users
}

is_reconciler if {
	user in reconciler_users
}

is_olake if {
	user in olake_users
}

res_table := object.get(object.get(action, "resource", {}), "table", {})

res_schema_obj := object.get(object.get(action, "resource", {}), "schema", {})

schema_name := res_table.schemaName if {
	res_table.schemaName
} else := res_schema_obj.schemaName if {
	res_schema_obj.schemaName
} else := ""

is_staging_schema(s) if {
	s == "_staging"
}

is_staging_schema(s) if {
	endswith(s, "_staging")
}

is_staging_schema(s) if {
	endswith(s, "._staging")
}

is_raw_schema(s) if {
	s == "_raw"
}

is_raw_schema(s) if {
	endswith(s, "_raw")
}

is_raw_schema(s) if {
	startswith(s, "_raw.")
}

procedure_or_function_ops := {
	"ExecuteProcedure",
	"ExecuteTableProcedure",
	"ExecuteTableFunction",
	"CreateFunction",
	"DropFunction",
	"ExecuteFunction",
	"ShowFunctions",
	"CreateViewWithSelectFromColumns",
	"ImpersonateUser",
	"SetSystemProperty",
	"SetSystemSessionProperty",
	"SetCatalogSessionProperty",
	"SetRole",
}

is_definer_view if {
	op in {"CreateView", "CreateMaterializedView"}
	props := object.get(res_table, "properties", {})
	sec := lower(object.get(props, "security", ""))
	sec == "definer"
}

is_definer_view if {
	op in {"CreateView", "CreateMaterializedView"}
	view_obj := object.get(object.get(action, "resource", {}), "view", {})
	sec := lower(object.get(view_obj, "security", ""))
	sec == "definer"
}

write_ops := {
	"CreateTable",
	"InsertIntoTable",
	"DeleteFromTable",
	"UpdateTableColumns",
	"DropTable",
	"TruncateTable",
	"RenameTable",
	"AddColumn",
	"DropColumn",
	"RenameColumn",
	"AlterColumn",
	"SetTableProperties",
	"SetTableComment",
	"SetColumnComment",
	"CreateView",
	"CreateMaterializedView",
	"RenameView",
	"DropView",
	"SetViewComment",
	"CreateSchema",
	"DropSchema",
	"RenameSchema",
	"SetSchemaAuthorization",
}

executor_allowed_general_ops := {
	"ExecuteQuery",
	"AccessCatalog",
	"FilterCatalogs",
	"ShowSchemas",
	"FilterSchemas",
	"ShowTables",
	"FilterTables",
	"ShowColumns",
	"FilterColumns",
	"SelectFromColumns",
}

executor_allowed_curated_write_ops := {
	"CreateTable",
	"InsertIntoTable",
	"DeleteFromTable",
	"UpdateTableColumns",
}

# Maintenance identity is permitted all platform-governed maintenance & procedure operations.
allow if {
	is_maintenance
	not is_definer_view
}

# Non-maintenance principals must never invoke procedures, table functions, functions, or SECURITY DEFINER views.
_base_non_maintenance_safe if {
	not is_maintenance
	not op in procedure_or_function_ops
	not is_definer_view
}

# Nobody except maintenance or olake may write into _raw namespaces.
_raw_write_blocked if {
	not is_maintenance
	not is_olake
	is_raw_schema(schema_name)
	op in write_ops
}

# OLake principal is restricted to _raw creation/writes and reads for metadata.
allow if {
	_base_non_maintenance_safe
	is_olake
	is_raw_schema(schema_name)
}

allow if {
	_base_non_maintenance_safe
	is_olake
	op in {"ExecuteQuery", "AccessCatalog", "FilterCatalogs", "ShowSchemas", "FilterSchemas"}
}

# Executor principal rules (ADR-118 §6):
# - Read operations everywhere Lakekeeper allows
# - Creating, writing, dropping tables ONLY in _staging namespaces
# - CTAS (CreateTable), MERGE (InsertIntoTable/UpdateTableColumns/DeleteFromTable) on curated schemas
# - Refuses schema/property/partition/namespace changes, renames, and views
allow if {
	_base_non_maintenance_safe
	is_executor
	not _raw_write_blocked
	op in executor_allowed_general_ops
}

allow if {
	_base_non_maintenance_safe
	is_executor
	not _raw_write_blocked
	is_staging_schema(schema_name)
	op in {"CreateTable", "InsertIntoTable", "DeleteFromTable", "UpdateTableColumns", "DropTable"}
}

allow if {
	_base_non_maintenance_safe
	is_executor
	not _raw_write_blocked
	not is_staging_schema(schema_name)
	op in executor_allowed_curated_write_ops
}

# Reconciler and OIDC user principals: allowed unless blocked by procedure/function, DEFINER view, or _raw write guards.
allow if {
	_base_non_maintenance_safe
	not is_executor
	not is_olake
	not _raw_write_blocked
}

# Batch evaluation mirrors Trino's filterResources index filtering.
batch contains i if {
	filter_resources := object.get(action, "filterResources", [])
	some i, raw_resource in filter_resources
	# regal ignore:with-outside-test-context
	allow with input.action.resource as raw_resource
}
