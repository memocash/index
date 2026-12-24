package attach

import (
	"context"
	"fmt"
	"time"

	"github.com/jchavannes/btcd/chaincfg/chainhash"
	"github.com/jchavannes/jgo/jutil"
	"github.com/memocash/index/db/client"
	"github.com/memocash/index/db/item/addr"
	"github.com/memocash/index/graph/model"
	"github.com/memocash/index/ref/bitcoin/memo"
	"github.com/memocash/index/ref/bitcoin/wallet"
)

type Lock struct {
	base
	Locks []*model.Lock
}

func ToLocks(ctx context.Context, fields []Field, locks []*model.Lock) error {
	t := Lock{
		base:  base{Ctx: ctx, Fields: fields},
		Locks: locks,
	}
	t.Wait.Add(2)
	go t.AttachProfiles()
	go t.AttachTxs()
	t.Wait.Wait()
	if len(t.Errors) > 0 {
		return fmt.Errorf("error attaching details to locks; %w", t.Errors[0])
	}
	return nil
}

func (l *Lock) GetLockAddrs() [][25]byte {
	l.Mutex.Lock()
	defer l.Mutex.Unlock()
	var lockAddrs [][25]byte
	for _, lock := range l.Locks {
		lockAddrs = append(lockAddrs, lock.Address.Addr())
	}
	return lockAddrs
}

func (l *Lock) AttachProfiles() {
	defer l.Wait.Done()
	if !l.HasField([]string{"profile"}) {
		return
	}
	var allProfiles []*model.Profile
	l.Mutex.Lock()
	for _, lock := range l.Locks {
		lock.Profile = &model.Profile{Address: lock.Address}
		allProfiles = append(allProfiles, lock.Profile)
	}
	l.Mutex.Unlock()
	if err := ToMemoProfiles(l.Ctx, GetPrefixFields(l.Fields, "profile"), allProfiles); err != nil {
		l.AddError(fmt.Errorf("error attaching to lock profiles; %w", err))
		return
	}
}

// getDistinctSeenTxs reads an address's history with each tx once, at its
// earliest row. A tx can have more than one row under an address, at
// different seen times (a tx first saved twice, or rows written by an older
// backfill that dated them by its own run time). Rows are read on past a
// repeat until the wanted number of distinct txs is found or the history
// ends, so a repeat neither appears twice nor takes the place of another
// tx. The wanted number is limit, or the largest page (client.ExLargeLimit)
// when there is no limit or a larger one, as for the read it replaces. This
// holds within one response: a client paging by (seen, tx) can still meet a
// tx again on a later page.
func getDistinctSeenTxs(ctx context.Context, address wallet.LockAddr, startUid []byte, limit uint32) ([]*addr.SeenTx, error) {
	const maxPage = uint32(client.ExLargeLimit)
	target := limit
	if target == 0 || target > maxPage {
		target = maxPage
	}
	var distinct []*addr.SeenTx
	var has = make(map[[32]byte]bool)
	for uint32(len(distinct)) < target {
		// One more than still needed, up to what one read can return: a
		// continued read may begin on the row the last one ended on, and
		// must still move forward.
		pageLimit := target - uint32(len(distinct)) + 1
		if pageLimit > maxPage {
			pageLimit = maxPage
		}
		page, err := addr.GetSeenTxs(ctx, address, startUid, pageLimit)
		if err != nil {
			return nil, err
		}
		for _, seenTx := range page {
			if !has[seenTx.TxHash] {
				has[seenTx.TxHash] = true
				distinct = append(distinct, seenTx)
			}
		}
		// Only a short read means the history has ended.
		if uint32(len(page)) < pageLimit {
			break
		}
		startUid = page[len(page)-1].GetUid()
	}
	if uint32(len(distinct)) > target {
		distinct = distinct[:target]
	}
	return distinct, nil
}

// AttachTxs reads each lock's history from its own address key, which holds
// exactly that address's outputs and spends.
func (l *Lock) AttachTxs() {
	defer l.Wait.Done()
	if !l.HasField([]string{"txs"}) {
		return
	}
	l.Mutex.Lock()
	defer l.Mutex.Unlock()
	txsField := l.Fields.GetField("txs")
	startDate, _ := model.UnmarshalDate(txsField.Arguments["start"])
	startTx, _ := txsField.Arguments["tx"].(string)
	limit, _ := model.UnmarshalUint32(txsField.Arguments["limit"])
	var allTxs []*model.Tx
	for _, lock := range l.Locks {
		var startUid []byte
		if time.Time(startDate).After(memo.GetGenesisTime()) {
			startUid = jutil.CombineBytes(lock.Address.LockAddr().Bytes(), jutil.GetTimeByteNanoBig(time.Time(startDate)))
			if len(startTx) > 0 {
				txHash, err := chainhash.NewHashFromStr(startTx)
				if err != nil {
					l.AddError(fmt.Errorf("error decoding start hash for lock txs resolver; %w", err))
					return
				}
				startUid = append(startUid, jutil.ByteReverse(txHash[:])...)
			}
		}
		seenTxs, err := getDistinctSeenTxs(l.Ctx, lock.Address.LockAddr(), startUid, uint32(limit))
		if err != nil {
			l.AddError(fmt.Errorf("error getting addr seen txs for lock txs resolver; %w", err))
			return
		}
		lock.Txs = make([]*model.Tx, len(seenTxs))
		for i := range seenTxs {
			lock.Txs[i] = &model.Tx{
				Hash: seenTxs[i].TxHash,
				Seen: model.Date(seenTxs[i].Seen),
			}
		}
		allTxs = append(allTxs, lock.Txs...)
	}
	if err := ToTxs(l.Ctx, txsField.Fields, allTxs); err != nil {
		l.AddError(fmt.Errorf("error attaching to lock transactions; %w", err))
		return
	}
}
