// Copyright (C) 2025 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package sqlite

import "github.com/jmoiron/sqlx"

type txPreparedStmts struct {
	*sqlx.Tx

	stmts map[string]*sqlx.Stmt

	// insertBlocksSQL caches the multi-row INSERT statement text used
	// by insertBlocksBatch, keyed by the number of rows in the batch.
	insertBlocksSQL map[int]string
	// insertBlocksArgs is the reusable argument buffer for
	// insertBlocksBatch. Exec copies the arguments synchronously, and
	// the transaction is used sequentially, so the buffer may be reused
	// between batches.
	insertBlocksArgs []any
}

func (p *txPreparedStmts) Preparex(query string) (*sqlx.Stmt, error) {
	if p.stmts == nil {
		p.stmts = make(map[string]*sqlx.Stmt)
	}
	stmt, ok := p.stmts[query]
	if ok {
		return stmt, nil
	}
	stmt, err := p.Tx.Preparex(query)
	if err != nil {
		return nil, wrap(err)
	}
	p.stmts[query] = stmt
	return stmt, nil
}

func (p *txPreparedStmts) Commit() error {
	for _, s := range p.stmts {
		s.Close()
	}
	return p.Tx.Commit()
}

func (p *txPreparedStmts) Rollback() error {
	for _, s := range p.stmts {
		s.Close()
	}
	return p.Tx.Rollback()
}
