package prompts

// GateObligation is a compact gate-feedback projection for coordinator templates.
type GateObligation struct {
	ID       string
	Purpose  string
	Satisfy  []string
	Missing  []string
	Required []string
}

// Clone isolates the prompt snapshot from the feedback catalog.
func (o GateObligation) Clone() GateObligation {
	o.Satisfy = append([]string(nil), o.Satisfy...)
	o.Missing = append([]string(nil), o.Missing...)
	o.Required = append([]string(nil), o.Required...)
	return o
}

// GateObligationRows supplies independent render data for workflow injects and kicks.
func GateObligationRows(obligations []GateObligation) []map[string]any {
	obligationRows := make([]map[string]any, len(obligations))
	for i, o := range obligations {
		o = o.Clone()
		obligationRows[i] = map[string]any{
			"id":       o.ID,
			"purpose":  o.Purpose,
			"satisfy":  o.Satisfy,
			"missing":  o.Missing,
			"required": o.Required,
		}
	}
	return obligationRows
}
