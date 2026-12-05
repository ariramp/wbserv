// Package status keeps the result of the last pass and serves the status page.
package status

import "time"

// Pass outcomes.
const (
	OutcomeOK      = "ok"                 // everything planned is on WB
	OutcomePartial = "partial"            // some sizes failed, the rest is on WB
	OutcomeFile    = "file_problem"       // file missing/empty/broken: WB was not touched
	OutcomeConfirm = "needs_confirmation" // mass change held back until a person confirms
	OutcomeDryRun  = "dry_run"            // plan computed, nothing sent
	OutcomeWB      = "wb_error"           // WB unavailable or refused access
)

// Issue severities.
const (
	SevError   = "error"   // not updated on WB
	SevWarning = "warning" // updated with a corrected value, or will be retried
	SevInfo    = "info"
)

// ItemIssue is one line of "what did not go through" on the status page.
type ItemIssue struct {
	Severity   string `json:"severity"`
	Stage      string `json:"stage"` // file | catalog | send | verify
	Barcode    string `json:"barcode,omitempty"`
	ChrtID     int64  `json:"chrtId,omitempty"`
	VendorCode string `json:"vendorCode,omitempty"`
	Size       string `json:"size,omitempty"`
	Line       int    `json:"line,omitempty"`
	FileValue  string `json:"fileValue,omitempty"`
	Sent       *int   `json:"sent,omitempty"`
	OnWB       *int   `json:"onWb,omitempty"`
	Reason     string `json:"reason"`
}

// StockRef is a size or barcode in the "not on WB" / "not in the file" lists.
type StockRef struct {
	Barcode    string `json:"barcode,omitempty"`
	ChrtID     int64  `json:"chrtId,omitempty"`
	VendorCode string `json:"vendorCode,omitempty"`
	Size       string `json:"size,omitempty"`
	Line       int    `json:"line,omitempty"`
	Amount     *int   `json:"amount,omitempty"`
}

// Change is one planned update.
type Change struct {
	ChrtID     int64  `json:"chrtId"`
	VendorCode string `json:"vendorCode"`
	Size       string `json:"size"`
	From       *int   `json:"from,omitempty"`
	To         int    `json:"to"`
}

// Plan summarises what a pass wants to change.
type Plan struct {
	Managed        int      `json:"managed"`
	Changes        int      `json:"changes"`
	Zeroing        int      `json:"zeroing"`
	MaxChangeShare float64  `json:"maxChangeShare"`
	MaxZeroShare   float64  `json:"maxZeroShare"`
	Sample         []Change `json:"sample"`
}

// FileInfo describes the stocks file used by the pass.
type FileInfo struct {
	Path    string    `json:"path"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"modTime"`
	Rows    int       `json:"rows"`
}

// Counts are the numbers shown at the top of the page.
type Counts struct {
	FileRows  int   `json:"fileRows"`
	Managed   int   `json:"managed"`   // sizes we know a usable amount for
	Planned   int   `json:"planned"`   // differ from WB (or from what we sent last time)
	Updated   int   `json:"updated"`   // sent and confirmed on WB
	Failed    int   `json:"failed"`    // WB rejected or did not apply
	NotSent   int   `json:"notSent"`   // temporary trouble, retried on the next pass
	Skipped   int   `json:"skipped"`   // bad value in the file, not updated
	NotOnWB   int   `json:"notOnWb"`   // barcodes from the file without a WB card
	NotInFile int   `json:"notInFile"` // sizes with stock on WB that the file does not mention
	Requests  int64 `json:"requests"`  // HTTP requests to WB during the pass

	ActiveOrders int `json:"activeOrders"` // new + confirm, not cancelled
	OtherOrders  int `json:"otherOrders"`  // complete or cancelled: not subtracted
	Reserved     int `json:"reserved"`     // units subtracted from the file because of active orders
	NotReserved  int `json:"notReserved"`  // active orders not subtracted (size not managed, or more orders than stock)
}

// Report is the result of one pass.
type Report struct {
	Warehouse   string      `json:"warehouse,omitempty"`
	WarehouseID int64       `json:"warehouseId,omitempty"`
	StartedAt   time.Time   `json:"startedAt"`
	FinishedAt  time.Time   `json:"finishedAt"`
	Mode        string      `json:"mode"` // reconcile | incremental
	Outcome     string      `json:"outcome"`
	Message     string      `json:"message,omitempty"`
	DryRun      bool        `json:"dryRun,omitempty"`
	File        *FileInfo   `json:"file,omitempty"`
	Counts      Counts      `json:"counts"`
	Issues      []ItemIssue `json:"issues"`
	NotOnWB     []StockRef  `json:"notOnWb"`
	NotInFile   []StockRef  `json:"notInFile"`
	NotInFileAt *time.Time  `json:"notInFileAt,omitempty"`
	Plan        *Plan       `json:"plan,omitempty"`
}

// Duration of the pass.
func (r *Report) Duration() time.Duration { return r.FinishedAt.Sub(r.StartedAt) }

// IssuesBy returns issues of one severity.
func (r *Report) IssuesBy(sev string) []ItemIssue {
	var out []ItemIssue
	for _, i := range r.Issues {
		if i.Severity == sev {
			out = append(out, i)
		}
	}
	return out
}

// MarkingReport is the result of handling marked orders in one pass.
type MarkingReport struct {
	StartedAt time.Time        `json:"startedAt"`
	DryRun    bool             `json:"dryRun,omitempty"`
	Message   string           `json:"message,omitempty"`
	Errors    []string         `json:"errors"`
	Supplies  []SupplyInfo     `json:"supplies"`
	Orders    []MarkedOrder    `json:"orders"`
	Codes     []MarkingCodeRow `json:"codes"`
}

// SupplyInfo is our supply for marked orders of one warehouse.
type SupplyInfo struct {
	WarehouseID int64  `json:"warehouseId"`
	ID          string `json:"id"`
	Note        string `json:"note"`
}

// MarkedOrder is one order of a marked product.
type MarkedOrder struct {
	OrderID     int64  `json:"orderId"`
	WarehouseID int64  `json:"warehouseId"`
	Article     string `json:"article"`
	Size        string `json:"size,omitempty"`
	Barcode     string `json:"barcode"`
	Status      string `json:"status"`
	Code        string `json:"code,omitempty"`
	Action      string `json:"action"`
	Error       string `json:"error,omitempty"`
}

// MarkingCodeRow is one code from the codes file.
type MarkingCodeRow struct {
	Line    int    `json:"line"`
	Code    string `json:"code"`
	Barcode string `json:"barcode"`
	Article string `json:"article,omitempty"`
	Size    string `json:"size,omitempty"`
	State   string `json:"state"`
	Error   string `json:"error,omitempty"`
}
