package wb

// Warehouse is a seller warehouse (GET /api/v3/warehouses).
type Warehouse struct {
	Name         string `json:"name"`
	OfficeID     int64  `json:"officeId"`
	ID           int64  `json:"id"`
	CargoType    int    `json:"cargoType"`
	DeliveryType int    `json:"deliveryType"`
	IsDeleting   bool   `json:"isDeleting"`
	IsProcessing bool   `json:"isProcessing"`
}

// SellerInfo is GET /api/v1/seller-info of the common API.
type SellerInfo struct {
	Name      string `json:"name"`
	SID       string `json:"sid"`
	TradeMark string `json:"tradeMark"`
}

// Size is one size of a card. Content API spells it chrtID (capital D).
type Size struct {
	ChrtID   int64    `json:"chrtID"`
	TechSize string   `json:"techSize"`
	WbSize   string   `json:"wbSize"`
	Skus     []string `json:"skus"`
}

// Card is a product card from POST /content/v2/get/cards/list.
type Card struct {
	NmID       int64  `json:"nmID"`
	VendorCode string `json:"vendorCode"`
	Title      string `json:"title"`
	Sizes      []Size `json:"sizes"`
	UpdatedAt  string `json:"updatedAt"`
}

// Cursor of the cards list. UpdatedAt is kept as a string and sent back
// as is, so no precision is lost on the way.
type Cursor struct {
	UpdatedAt string `json:"updatedAt,omitempty"`
	NmID      int64  `json:"nmID,omitempty"`
	Total     int    `json:"total,omitempty"`
}

// CardsPage is one page of the cards list.
type CardsPage struct {
	Cards  []Card `json:"cards"`
	Cursor Cursor `json:"cursor"`
}

// Stock is the amount of one size on a seller warehouse.
// Marketplace API spells it chrtId (small d).
type Stock struct {
	ChrtID int64 `json:"chrtId"`
	Amount int   `json:"amount"`
}

// MaxStocksPerRequest is the limit of the stocks methods.
const MaxStocksPerRequest = 1000
