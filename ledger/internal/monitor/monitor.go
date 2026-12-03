// Package monitor holds the invariant checks. Tests call them after every
// step; a scheduled job will run them in production.
package monitor

import (
	"context"
	"fmt"

	"github.com/raphi011/cbs/ledger/internal/store"
)

// Balanced checks invariant 1 for the tenant of the transaction behind q:
// debits equal credits per transaction, entity and asset, and balances sum
// to zero per entity and asset.
// shortcut: scans every posting of the tenant; take a sample of accounts and
// a time window when the production monitor is built (chunk 4).
func Balanced(ctx context.Context, q *store.Queries) error {
	transactions, err := q.ListUnbalancedTransactions(ctx)
	if err != nil {
		return err
	}
	if len(transactions) > 0 {
		return fmt.Errorf("monitor: debits differ from credits in (transaction, entity, asset) %v", transactions)
	}
	books, err := q.ListUnbalancedBooks(ctx)
	if err != nil {
		return err
	}
	if len(books) > 0 {
		return fmt.Errorf("monitor: balances do not sum to zero for (entity, asset) %v", books)
	}
	return nil
}
