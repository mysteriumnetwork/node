/*
 * Copyright (C) 2026 The "MysteriumNetwork/node" Authors.
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU General Public License for more details.
 *
 * You should have received a copy of the GNU General Public License
 * along with this program.  If not, see <http://www.gnu.org/licenses/>.
 */

package pingpong

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/stretchr/testify/assert"

	"github.com/mysteriumnetwork/node/core/storage/boltdb"
	"github.com/mysteriumnetwork/node/eventbus"
	"github.com/mysteriumnetwork/node/identity"
	"github.com/mysteriumnetwork/node/market"
	"github.com/mysteriumnetwork/node/mocks"
	"github.com/mysteriumnetwork/node/p2p"
	"github.com/mysteriumnetwork/node/pb"
	"github.com/mysteriumnetwork/node/session"
	"github.com/mysteriumnetwork/node/session/mbtime"
	"github.com/mysteriumnetwork/payments/crypto"
)

// sessionTestPromised is what the consumer has promised before the session.
const sessionTestPromised = 300

var sessionTestProvider = identity.FromAddress("0x441Da57A51e42DAB7Daf55909Af93A9b00eEF23C")

type sessionTestSender func(crypto.ExchangeMessage) error

func (f sessionTestSender) Send(em crypto.ExchangeMessage) error { return f(em) }

// startSessionTestPayer starts a payer and returns it with its result.
func startSessionTestPayer(t *testing.T, deps InvoicePayerDeps) (*InvoicePayer, <-chan error) {
	ks := identity.NewMockKeystore()
	acc, err := ks.NewAccount("")
	assert.NoError(t, err)
	assert.NoError(t, ks.Unlock(acc, ""))
	consumer := identity.FromAddress(acc.Address.Hex())

	totals := NewConsumerTotalsStorage(eventbus.New())
	assert.NoError(t, totals.Store(deps.ChainID, consumer, common.Address{}, big.NewInt(sessionTestPromised)))

	deps.Ks = ks
	deps.Identity = consumer
	deps.Peer = sessionTestProvider
	deps.ConsumerTotalsStorage = totals
	deps.AddressProvider = &mockAddressProvider{}
	deps.EventBus = mocks.NewEventBus()

	payer := NewInvoicePayer(deps)
	result := make(chan error, 1)
	go func() { result <- payer.Start() }()
	t.Cleanup(payer.Stop)

	return payer, result
}

func TestInvoicePayer_PaysSession(t *testing.T) {
	invoices := make(chan crypto.Invoice)
	sent := make(chan crypto.ExchangeMessage, 10)
	payer, result := startSessionTestPayer(t, InvoicePayerDeps{
		InvoiceChan: invoices,
		PeerExchangeMessageSender: sessionTestSender(func(em crypto.ExchangeMessage) error {
			sent <- em
			return nil
		}),
		TimeTracker: &mockTimeTracker{timeToReturn: time.Minute},
		AgreedPrice: *market.NewPrice(60000, 0),
	})

	steps := []struct {
		name             string
		agreement, total int64
		promised         int64
	}{
		{name: "first invoice", agreement: 7, total: 500, promised: sessionTestPromised + 500},
		{name: "next invoice", agreement: 7, total: 1000, promised: sessionTestPromised + 1000},
		{name: "repeated invoice", agreement: 7, total: 1000, promised: sessionTestPromised + 1000},
		{name: "outdated invoice", agreement: 7, total: 700},
		{name: "new agreement", agreement: 8, total: 100, promised: sessionTestPromised + 1100},
		{name: "outdated invoice of the new agreement", agreement: 8, total: 50},
	}
	for _, step := range steps {
		select {
		case invoices <- crypto.Invoice{
			AgreementID:    big.NewInt(step.agreement),
			AgreementTotal: big.NewInt(step.total),
			TransactorFee:  new(big.Int),
			Hashlock:       strings.Repeat("ab", 32),
			Provider:       sessionTestProvider.Address,
		}:
		case err := <-result:
			t.Fatalf("%s: the payer ended the session: %v", step.name, err)
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: the payer does not take the invoice", step.name)
		}

		if step.promised == 0 {
			continue
		}
		select {
		case em := <-sent:
			assert.Equal(t, big.NewInt(step.total), em.AgreementTotal, step.name)
			assert.Equal(t, big.NewInt(step.promised), em.Promise.Amount, step.name)
		case err := <-result:
			t.Fatalf("%s: the payer ended the session: %v", step.name, err)
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: no payment", step.name)
		}
	}

	payer.Stop()
	assert.NoError(t, <-result)
	assert.Empty(t, sent)
	assert.Equal(t, big.NewInt(1100), payer.sessionPromised)
	assert.Equal(t, big.NewInt(100), payer.lastInvoice.AgreementTotal)
}

func Test_validateInvoiceAmounts(t *testing.T) {
	tests := []struct {
		name    string
		change  func(*crypto.Invoice)
		wantErr error
	}{
		{"accepts proper invoice", func(*crypto.Invoice) {}, nil},
		{"errors on missing total", func(i *crypto.Invoice) { i.AgreementTotal = nil }, ErrInvalidInvoiceAmount},
		{"errors on total below range", func(i *crypto.Invoice) { i.AgreementTotal = big.NewInt(-1) }, ErrInvalidInvoiceAmount},
		{"errors on total above range", func(i *crypto.Invoice) { i.AgreementTotal = math.BigPow(2, 256) }, ErrInvalidInvoiceAmount},
		{"errors on missing agreement ID", func(i *crypto.Invoice) { i.AgreementID = nil }, ErrInvalidInvoiceAmount},
		{"errors on agreement ID below range", func(i *crypto.Invoice) { i.AgreementID = big.NewInt(-1) }, ErrInvalidInvoiceAmount},
		{"errors on agreement ID above range", func(i *crypto.Invoice) { i.AgreementID = math.BigPow(2, 256) }, ErrInvalidInvoiceAmount},
		{"errors on missing transactor fee", func(i *crypto.Invoice) { i.TransactorFee = nil }, ErrInvalidInvoiceAmount},
		{"errors on transactor fee", func(i *crypto.Invoice) { i.TransactorFee = big.NewInt(1) }, ErrInvalidInvoiceAmount},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			invoice := crypto.Invoice{
				AgreementID:    math.MaxBig256,
				AgreementTotal: big.NewInt(1000),
				TransactorFee:  new(big.Int),
			}
			tt.change(&invoice)
			assert.ErrorIs(t, validateInvoiceAmounts(invoice), tt.wantErr)
		})
	}
}

// sessionTestChannel passes the messages of a provider to the handler of its consumer.
type sessionTestChannel struct {
	handler p2p.HandlerFunc
}

func (c *sessionTestChannel) Handle(_ string, handler p2p.HandlerFunc) { c.handler = handler }

func (c *sessionTestChannel) Send(_ context.Context, _ string, msg *p2p.Message) (*p2p.Message, error) {
	return nil, c.handler(sessionTestContext{msg: msg})
}

type sessionTestContext struct {
	p2p.Context
	msg *p2p.Message
}

func (c sessionTestContext) Request() *p2p.Message     { return c.msg }
func (c sessionTestContext) PeerID() identity.Identity { return sessionTestProvider }

func TestInvoiceReceiver(t *testing.T) {
	channel := &sessionTestChannel{}
	invoices, err := invoiceReceiver(channel, make(chan struct{}))
	assert.NoError(t, err)

	send := func(transactorFee string) error {
		_, err := channel.Send(context.Background(), p2p.TopicPaymentInvoice, p2p.ProtoMessage(&pb.Invoice{
			AgreementID:    "7",
			AgreementTotal: "1000",
			TransactorFee:  transactorFee,
			Provider:       sessionTestProvider.Address,
		}))
		return err
	}

	if err := send("0"); err != nil {
		t.Fatal(err)
	}
	invoice := <-invoices
	assert.Equal(t, big.NewInt(7), invoice.AgreementID)
	assert.Equal(t, big.NewInt(1000), invoice.AgreementTotal)

	assert.ErrorIs(t, send("1"), ErrInvalidInvoiceAmount)
	assert.Empty(t, invoices)
}

type sessionTestPromiseHandler struct {
	requested chan crypto.ExchangeMessage
}

func (h *sessionTestPromiseHandler) RequestPromise(_ []byte, em crypto.ExchangeMessage, _ identity.Identity, _ string) <-chan error {
	h.requested <- em
	done := make(chan error)
	close(done)
	return done
}

// The payer has to pay every invoice of a real provider.
func TestInvoicePayer_PaysInvoiceTracker(t *testing.T) {
	bolt, err := boltdb.NewStorage(t.TempDir())
	assert.NoError(t, err)
	defer bolt.Close()

	channel := &sessionTestChannel{}
	stop := make(chan struct{})
	invoices, err := invoiceReceiver(channel, stop)
	assert.NoError(t, err)

	price := *market.NewPrice(3_600_000_000, 0)
	exchangeMessages := make(chan crypto.ExchangeMessage)
	payerTime := session.NewTracker(mbtime.Now)
	payer, payerResult := startSessionTestPayer(t, InvoicePayerDeps{
		InvoiceChan:  invoices,
		ReceiverStop: stop,
		PeerExchangeMessageSender: sessionTestSender(func(em crypto.ExchangeMessage) error {
			// The provider notes an invoice as sent only after the consumer has confirmed it.
			time.Sleep(50 * time.Millisecond)
			exchangeMessages <- em
			return nil
		}),
		TimeTracker: &payerTime,
		AgreedPrice: price,
	})

	handler := &sessionTestPromiseHandler{requested: make(chan crypto.ExchangeMessage, 100)}
	trackerTime := session.NewTracker(mbtime.Now)
	tracker := NewInvoiceTracker(InvoiceTrackerDeps{
		AgreedPrice:                price,
		Peer:                       payer.deps.Identity,
		PeerInvoiceSender:          NewInvoiceSender(channel),
		InvoiceStorage:             NewProviderInvoiceStorage(NewInvoiceStorage(bolt)),
		TimeTracker:                &trackerTime,
		ChargePeriod:               time.Millisecond,
		LimitChargePeriod:          time.Millisecond,
		ChargePeriodLeeway:         15 * time.Minute,
		MaxNotPaidInvoice:          big.NewInt(0),
		LimitNotPaidInvoice:        big.NewInt(0),
		ExchangeMessageChan:        exchangeMessages,
		ExchangeMessageWaitTimeout: 10 * time.Second,
		ProviderID:                 sessionTestProvider,
		AddressProvider:            &mockAddressProvider{},
		EventBus:                   mocks.NewEventBus(),
		HermesStatusChecker:        &mockHermesStatusChecker{statusToReturn: HermesStatus{IsActive: true}},
		PromiseHandler:             handler,
	})
	trackerResult := make(chan error, 1)
	go func() { trackerResult <- tracker.Start() }()

	last := new(big.Int)
	for range 4 {
		select {
		case em := <-handler.requested:
			assert.GreaterOrEqual(t, em.AgreementTotal.Cmp(last), 0)
			assert.Equal(t, new(big.Int).Add(big.NewInt(sessionTestPromised), em.AgreementTotal), em.Promise.Amount)
			last = em.AgreementTotal
		case err := <-payerResult:
			t.Fatalf("the payer ended the session: %v", err)
		case err := <-trackerResult:
			t.Fatalf("the provider ended the session: %v", err)
		case <-time.After(15 * time.Second):
			t.Fatal("no payment")
		}
	}

	tracker.Stop()
	payer.Stop()
	<-trackerResult
}
