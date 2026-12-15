package vocabsets

import (
	"context"
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/test/contract/invariants/promptrender"
)

func TestMain(m *testing.M) {
	stock, err := promptrender.LoadStock(context.Background())
	if err != nil {
		println("vocabsets: load stock catalog:", err.Error())
		os.Exit(1)
	}
	extpacks.SetActive(stock.Catalog)
	os.Exit(m.Run())
}
