package mcp

// Минимальный построитель JSON Schema для inputSchema инструментов. Полноценный
// JSON Schema не нужен: аргументы дополнительно проверяются валидаторами registry.

type schemaObj map[string]any

func objectSchema(props schemaObj, required ...string) schemaObj {
	s := schemaObj{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func strProp(desc string) schemaObj { return schemaObj{"type": "string", "description": desc} }

func boolProp(desc string) schemaObj { return schemaObj{"type": "boolean", "description": desc} }
