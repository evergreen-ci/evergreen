package apimodels

// ReportEngFlowCostRequest is the request body for a host task reporting the
// EngFlow remote execution cost of its own bazel invocations.
type ReportEngFlowCostRequest struct {
	// Execution must match the task's current execution or the report no-ops.
	Execution int `json:"execution"`
	// EngFlowInvocationIDs are the EngFlow invocations the cost was estimated from.
	EngFlowInvocationIDs []string `json:"engflow_invocation_ids,omitempty"`
	// EstimatedCostUSD is the producer's total estimate for the task; the
	// producer owns the pricing formula. WorkerHours and RateUSDPerWorkerHour
	// are its inputs.
	EstimatedCostUSD     float64 `json:"estimated_cost_usd"`
	WorkerHours          float64 `json:"worker_hours"`
	RateUSDPerWorkerHour float64 `json:"rate_usd_per_worker_hour"`
}

// ReportEngFlowCostResponse is the outcome of reporting a task's EngFlow cost.
type ReportEngFlowCostResponse struct {
	Outcome string `json:"outcome"`
	// Reason is set when the report was a no-op.
	Reason string `json:"reason,omitempty"`
}
