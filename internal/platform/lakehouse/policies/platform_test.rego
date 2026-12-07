package trino_platform_test

import data.trino_platform
import rego.v1

# ADR-118 §11 item 8 & item 9 policy tests (D2).

_plat_cfg := {
	"maintenance_users": ["maintenance"],
	"executor_users": ["executor"],
	"reconciler_users": ["reconciler"],
	"olake_users": ["olake"],
}

_req(user, op, schema, props) := {
	"context": {"identity": {"user": user}},
	"action": {
		"operation": op,
		"resource": {"table": {
			"catalogName": "acme_waypoint",
			"schemaName": schema,
			"tableName": "orders",
			"properties": props,
		}},
	},
}

# Item 8: reconciler may create/evolve/grant under tenants and define INVOKER views over _raw,
# but must never create/write under _raw or create SECURITY DEFINER views.
test_reconciler_tenants_and_invoker_view_allowed if {
	trino_platform.allow with data.platform_config as _plat_cfg with input as _req("reconciler", "CreateTable", "tenants.sales", {})
	trino_platform.allow with data.platform_config as _plat_cfg with input as _req("reconciler", "CreateView", "tenants.sales", {"security": "INVOKER"})
	trino_platform.allow with data.platform_config as _plat_cfg with input as _req("reconciler", "SelectFromColumns", "_raw", {})
}

test_reconciler_raw_write_refused if {
	not trino_platform.allow with data.platform_config as _plat_cfg with input as _req("reconciler", "CreateTable", "_raw", {})
	not trino_platform.allow with data.platform_config as _plat_cfg with input as _req("reconciler", "InsertIntoTable", "_raw", {})
}

test_security_definer_view_refused_all_principals if {
	not trino_platform.allow with data.platform_config as _plat_cfg with input as _req("reconciler", "CreateView", "tenants.sales", {"security": "DEFINER"})
	not trino_platform.allow with data.platform_config as _plat_cfg with input as _req("executor", "CreateMaterializedView", "tenants.sales", {"security": "definer"})
	not trino_platform.allow with data.platform_config as _plat_cfg with input as _req("maintenance", "CreateView", "tenants.sales", {"security": "DEFINER"})
}

# Item 8: application principals are refused procedures, table procedures, table functions, and functions.
test_procedures_and_functions_refused_non_maintenance if {
	ops := ["ExecuteProcedure", "ExecuteTableProcedure", "ExecuteTableFunction", "CreateFunction", "DropFunction", "ExecuteFunction", "ShowFunctions"]
	every op in ops {
		not trino_platform.allow with data.platform_config as _plat_cfg with input as _req("reconciler", op, "tenants.sales", {})
		not trino_platform.allow with data.platform_config as _plat_cfg with input as _req("executor", op, "tenants.sales", {})
		not trino_platform.allow with data.platform_config as _plat_cfg with input as _req("oidc~user-1", op, "tenants.sales", {})
	}
}

# Item 8: maintenance identity is allowed Iceberg maintenance procedures.
test_maintenance_allowed_procedures if {
	trino_platform.allow with data.platform_config as _plat_cfg with input as _req("maintenance", "ExecuteProcedure", "tenants.sales", {})
	trino_platform.allow with data.platform_config as _plat_cfg with input as _req("maintenance", "ExecuteTableProcedure", "tenants.sales", {})
}

# Item 8: executor limited strictly to staging table create/write/drop, curated CTAS/MERGE/DELETE, and reads.
test_executor_operation_policy if {
	trino_platform.allow with data.platform_config as _plat_cfg with input as _req("executor", "CreateTable", "tenants.sales._staging", {})
	trino_platform.allow with data.platform_config as _plat_cfg with input as _req("executor", "DropTable", "tenants.sales._staging", {})
	trino_platform.allow with data.platform_config as _plat_cfg with input as _req("executor", "CreateTable", "tenants.sales.curated", {})
	trino_platform.allow with data.platform_config as _plat_cfg with input as _req("executor", "InsertIntoTable", "tenants.sales.curated", {})
	trino_platform.allow with data.platform_config as _plat_cfg with input as _req("executor", "UpdateTableColumns", "tenants.sales.curated", {})
	trino_platform.allow with data.platform_config as _plat_cfg with input as _req("executor", "DeleteFromTable", "tenants.sales.curated", {})
	trino_platform.allow with data.platform_config as _plat_cfg with input as _req("executor", "SelectFromColumns", "_raw", {})

	forbidden := ["DropTable", "RenameTable", "AddColumn", "DropColumn", "RenameColumn", "AlterColumn", "SetTableProperties", "SetTableComment", "CreateView", "CreateSchema", "DropSchema", "RenameSchema"]
	every op in forbidden {
		not trino_platform.allow with data.platform_config as _plat_cfg with input as _req("executor", op, "tenants.sales.curated", {})
	}
	not trino_platform.allow with data.platform_config as _plat_cfg with input as _req("executor", "InsertIntoTable", "_raw", {})
}

# Item 9: caller cannot override impersonated identity, session limits, or role.
test_session_and_impersonation_overrides_refused if {
	override_ops := ["ImpersonateUser", "SetSystemProperty", "SetSystemSessionProperty", "SetCatalogSessionProperty", "SetRole"]
	every op in override_ops {
		not trino_platform.allow with data.platform_config as _plat_cfg with input as _req("oidc~user-1", op, "tenants.sales", {})
		not trino_platform.allow with data.platform_config as _plat_cfg with input as _req("executor", op, "tenants.sales", {})
		not trino_platform.allow with data.platform_config as _plat_cfg with input as _req("reconciler", op, "tenants.sales", {})
	}
}

# Batch filter checks index filtering consistency.
test_batch_filtering if {
	res := trino_platform.batch with data.platform_config as _plat_cfg with input as {
		"context": {"identity": {"user": "executor"}},
		"action": {
			"operation": "CreateTable",
			"filterResources": [
				{"table": {"catalogName": "acme_waypoint", "schemaName": "tenants.sales.curated", "tableName": "t1"}},
				{"table": {"catalogName": "acme_waypoint", "schemaName": "_raw", "tableName": "raw_bad"}},
			],
		},
	}
	res == {0}
}
