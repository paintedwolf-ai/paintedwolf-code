package api

// OperationSpec describes one generated HTTP operation for security suite coverage.
type OperationSpec struct {
	ID     string
	Method string
	Path   string
}

// OperationCatalog returns every generated API operation in catalog order.
func OperationCatalog() []OperationSpec {
	out := make([]OperationSpec, len(allGeneratedOperations))
	for i, op := range allGeneratedOperations {
		out[i] = OperationSpec{ID: op.ID, Method: op.Method, Path: op.Path}
	}
	return out
}
