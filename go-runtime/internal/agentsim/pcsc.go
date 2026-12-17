package agentsim

import (
	"errors"

	"github.com/ebfe/scard"
)

type PCSCConnector struct{}

// ExclusivePCSCConnector acquires only exclusive WinSCard/PC/SC connections
// with zero fallback to ShareShared (used by standalone Local-Only mode).
type ExclusivePCSCConnector struct{}

type pcscCard struct {
	unpowerOnClose bool
	exclusive      bool
	context        *scard.Context
	card           *scard.Card
}

func (PCSCConnector) Connect(readerName string) (Card, error) {
	return connectPCSC(readerName, false)
}

// ConnectExclusive acquires an exclusive WinSCard/PC/SC connection with no
// fallback to ShareShared, enforcing single-owner hardware isolation.
func (PCSCConnector) ConnectExclusive(readerName string) (Card, error) {
	return connectPCSC(readerName, true)
}

func (ExclusivePCSCConnector) Connect(readerName string) (Card, error) {
	return connectPCSC(readerName, true)
}

func (ExclusivePCSCConnector) ConnectExclusive(readerName string) (Card, error) {
	return connectPCSC(readerName, true)
}

func connectPCSC(readerName string, exclusiveOnly bool) (Card, error) {
	context, err := scard.EstablishContext()
	if err != nil {
		return nil, err
	}
	var card *scard.Card
	var failures []error
	acquiredExclusive := false
	shareModes := []scard.ShareMode{scard.ShareExclusive, scard.ShareShared}
	if exclusiveOnly {
		shareModes = []scard.ShareMode{scard.ShareExclusive}
	}
	for _, shareMode := range shareModes {
		for _, protocol := range []scard.Protocol{scard.ProtocolT0, scard.ProtocolT1, scard.ProtocolAny} {
			card, err = context.Connect(readerName, shareMode, protocol)
			if err == nil {
				acquiredExclusive = shareMode == scard.ShareExclusive
				break
			}
			failures = append(failures, err)
		}
		if card != nil {
			break
		}
		if !errors.Is(err, scard.ErrSharingViolation) {
			break
		}
	}
	if card == nil {
		_ = context.Release()
		return nil, errors.Join(failures...)
	}
	return &pcscCard{context: context, card: card, exclusive: acquiredExclusive}, nil
}

func (card *pcscCard) IsExclusive() bool {
	return card != nil && card.exclusive
}

func (card *pcscCard) BeginTransaction() error {
	return card.card.BeginTransaction()
}

func (card *pcscCard) EndTransaction() error {
	return card.card.EndTransaction(scard.LeaveCard)
}

func (card *pcscCard) Transmit(command []byte) ([]byte, error) {
	return card.card.Transmit(command)
}

func (card *pcscCard) Close() error {
	disposition := scard.LeaveCard
	if card.unpowerOnClose {
		disposition = scard.UnpowerCard
	}
	return errors.Join(card.card.Disconnect(disposition), card.context.Release())
}

// Match lpac's PC/SC power cycle after an explicit profile state change only.
func (card *pcscCard) UnpowerOnClose() { card.unpowerOnClose = true }
