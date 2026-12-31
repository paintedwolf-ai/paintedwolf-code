package search

// SetRegexWorkSteps lowers the work one record may spend, so a program-entry
// test reaches the stop in little work instead of racing the inline wait.
func (o *Owners) SetRegexWorkSteps(steps int64) { o.regex.WorkSteps = steps }
