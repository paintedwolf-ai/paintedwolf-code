package main

import (
	"context"

	"example.com/fixture/store"
)

func main() {
	ctx := store.WithUser(context.Background(), "u")
	_ = store.User(ctx)
	_ = store.Tenant(ctx)
	store.Save()
	_ = store.Load()
	_ = store.Ledger()
	store.Query()
	store.Platform()
	_ = store.Encode()
	_ = store.Phase()
	repo := store.NewLiveRepo()
	repo.Put()
	_ = repo.Get()
}
