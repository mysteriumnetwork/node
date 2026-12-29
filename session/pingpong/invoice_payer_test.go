/*
 * Copyright (C) 2019 The "MysteriumNetwork/node" Authors.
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
	"math/big"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/mysteriumnetwork/node/core/connection/connectionstate"
	"github.com/mysteriumnetwork/node/core/storage/boltdb"
	"github.com/mysteriumnetwork/node/eventbus"
	"github.com/mysteriumnetwork/node/identity"
	"github.com/mysteriumnetwork/node/market"
	"github.com/mysteriumnetwork/node/mocks"
	"github.com/mysteriumnetwork/node/session"
	"github.com/mysteriumnetwork/node/session/mbtime"
	"github.com/mysteriumnetwork/node/session/pingpong/event"
	"github.com/mysteriumnetwork/payments/crypto"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
)

type MockPeerExchangeMessageSender struct {
	mockError     error
	chanToWriteTo chan crypto.ExchangeMessage
}

func (mpems *MockPeerExchangeMessageSender) Send(em crypto.ExchangeMessage) error {
	if mpems.chanToWriteTo != nil {
		mpems.chanToWriteTo <- em
	}
	return mpems.mockError
}

func Test_InvoicePayer_Start_Stop(t *testing.T) {
	ks := identity.NewMockKeystore()
	acc, err := ks.NewAccount("")
	assert.Nil(t, err)

	mockSender := &MockPeerExchangeMessageSender{
		chanToWriteTo: make(chan crypto.ExchangeMessage, 10),
	}

	invoiceChan := make(chan crypto.Invoice)
	tracker := session.NewTracker(mbtime.Now)
	totalsStorage := NewConsumerTotalsStorage(eventbus.New())
	deps := InvoicePayerDeps{
		InvoiceChan:               invoiceChan,
		PeerExchangeMessageSender: mockSender,
		ConsumerTotalsStorage:     totalsStorage,
		TimeTracker:               &tracker,
		Ks:                        ks,
		AddressProvider:           &mockAddressProvider{},
		Identity:                  identity.FromAddress(acc.Address.Hex()),
		Peer:                      identity.FromAddress("0x441Da57A51e42DAB7Daf55909Af93A9b00eEF23C"),
		EventBus:                  mocks.NewEventBus(),
		AgreedPrice:               *market.NewPrice(600, 0),
	}
	InvoicePayer := NewInvoicePayer(deps)

	go func() {
		time.Sleep(time.Nanosecond * 10)
		InvoicePayer.Stop()
	}()

	err = InvoicePayer.Start()
	assert.Nil(t, err)
}

func Test_InvoicePayer_CountsOnlyItsOwnConnectionTraffic(t *testing.T) {
	ks := identity.NewMockKeystore()
	acc, err := ks.NewAccount("")
	assert.Nil(t, err)

	bus := eventbus.New()
	tracker := session.NewTracker(mbtime.Now)
	payer := NewInvoicePayer(InvoicePayerDeps{
		InvoiceChan:               make(chan crypto.Invoice),
		PeerExchangeMessageSender: &MockPeerExchangeMessageSender{},
		ConsumerTotalsStorage:     NewConsumerTotalsStorage(eventbus.New()),
		TimeTracker:               &tracker,
		Ks:                        ks,
		AddressProvider:           &mockAddressProvider{},
		Identity:                  identity.FromAddress(acc.Address.Hex()),
		Peer:                      identity.FromAddress("0x441Da57A51e42DAB7Daf55909Af93A9b00eEF23C"),
		EventBus:                  bus,
		AgreedPrice:               *market.NewPrice(600, 0),
		SenderUUID:                "own-connection",
	})

	done := make(chan error)
	go func() { done <- payer.Start() }()
	defer func() {
		payer.Stop()
		assert.Nil(t, <-done)
	}()

	publish := func(topic, connectionUUID string, bytes uint64) {
		bus.Publish(topic, connectionstate.AppEventConnectionStatistics{
			UUID:  connectionUUID,
			Stats: connectionstate.Statistics{BytesSent: bytes, BytesReceived: bytes},
		})
	}

	// Start subscribes in the background, so publish until the payer counts its traffic.
	assert.Eventually(t, func() bool {
		publish(connectionstate.AppTopicConnectionStatisticsOf("own-connection"), "own-connection", 10)
		return payer.getDataTransferred() == DataTransferred{Up: 10, Down: 10}
	}, 2*time.Second, 10*time.Millisecond)

	publish(connectionstate.AppTopicConnectionStatistics, "other-connection", 1<<30)
	publish(connectionstate.AppTopicConnectionStatisticsOf("other-connection"), "other-connection", 1<<30)

	assert.Equal(t, DataTransferred{Up: 10, Down: 10}, payer.getDataTransferred())
}

func Test_InvoicePayer_IgnoresOtherConnectionsWithoutOwnTopic(t *testing.T) {
	payer := NewInvoicePayer(InvoicePayerDeps{SenderUUID: "own-connection"})

	payer.consumeDataTransferredEvent(connectionstate.AppEventConnectionStatistics{
		UUID:  "other-connection",
		Stats: connectionstate.Statistics{BytesSent: 1 << 30, BytesReceived: 1 << 30},
	})
	assert.Equal(t, DataTransferred{}, payer.getDataTransferred())

	legacy := NewInvoicePayer(InvoicePayerDeps{})
	assert.Equal(t, connectionstate.AppTopicConnectionStatistics, legacy.statisticsTopic())
	legacy.consumeDataTransferredEvent(connectionstate.AppEventConnectionStatistics{
		UUID:  "any-connection",
		Stats: connectionstate.Statistics{BytesSent: 5, BytesReceived: 7},
	})
	assert.Equal(t, DataTransferred{Up: 5, Down: 7}, legacy.getDataTransferred())
}

func Test_InvoicePayer_SendsMessage(t *testing.T) {
	dir, err := os.MkdirTemp("", "exchange_message_tracker_test")
	assert.Nil(t, err)
	defer os.RemoveAll(dir)

	ks := identity.NewMockKeystore()
	acc, err := ks.NewAccount("")
	assert.Nil(t, err)

	err = ks.Unlock(acc, "")
	assert.Nil(t, err)

	mockSender := &MockPeerExchangeMessageSender{
		chanToWriteTo: make(chan crypto.ExchangeMessage, 10),
	}

	invoiceChan := make(chan crypto.Invoice)
	bolt, err := boltdb.NewStorage(dir)
	assert.Nil(t, err)
	defer bolt.Close()

	tracker := session.NewTracker(mbtime.Now)
	totalsStorage := NewConsumerTotalsStorage(eventbus.New())
	totalsStorage.Store(1, identity.FromAddress(acc.Address.Hex()), common.Address{}, big.NewInt(10))
	deps := InvoicePayerDeps{
		InvoiceChan:               invoiceChan,
		PeerExchangeMessageSender: mockSender,
		ConsumerTotalsStorage:     totalsStorage,
		TimeTracker:               &tracker,
		EventBus:                  mocks.NewEventBus(),
		ChainID:                   1,
		Ks:                        ks,
		AddressProvider:           &mockAddressProvider{},
		Identity:                  identity.FromAddress(acc.Address.Hex()),
		Peer:                      identity.FromAddress("0x441Da57A51e42DAB7Daf55909Af93A9b00eEF23C"),
		AgreedPrice:               *market.NewPrice(600, 0),
	}
	InvoicePayer := NewInvoicePayer(deps)

	mockInvoice := crypto.Invoice{
		AgreementID:    big.NewInt(1),
		AgreementTotal: big.NewInt(0),
		TransactorFee:  big.NewInt(0),
		Hashlock:       "0x441Da57A51e42DAB7Daf55909Af93A9b00eEF23C",
		Provider:       deps.Peer.Address,
	}

	testDone := make(chan struct{})

	defer InvoicePayer.Stop()
	go func() {
		err := InvoicePayer.Start()
		assert.Nil(t, err)
		testDone <- struct{}{}
	}()

	invoiceChan <- mockInvoice

	exchangeMessage := <-mockSender.chanToWriteTo
	InvoicePayer.Stop()

	addr, err := exchangeMessage.RecoverConsumerIdentity()
	assert.Nil(t, err)
	assert.Equal(t, acc.Address.Hex(), addr.Hex())
	assert.Equal(t, big.NewInt(10), exchangeMessage.Promise.Amount)

	<-testDone
}

func Test_InvoicePayer_SendsMessage_OnFreeService(t *testing.T) {
	dir, err := os.MkdirTemp("", "exchange_message_tracker_test")
	assert.Nil(t, err)
	defer os.RemoveAll(dir)

	ks := identity.NewMockKeystore()
	acc, err := ks.NewAccount("")
	assert.Nil(t, err)

	err = ks.Unlock(acc, "")
	assert.Nil(t, err)

	mockSender := &MockPeerExchangeMessageSender{
		chanToWriteTo: make(chan crypto.ExchangeMessage, 10),
	}

	invoiceChan := make(chan crypto.Invoice)
	bolt, err := boltdb.NewStorage(dir)
	assert.Nil(t, err)
	defer bolt.Close()

	tracker := session.NewTracker(mbtime.Now)
	totalsStorage := NewConsumerTotalsStorage(eventbus.New())
	totalsStorage.Store(1, identity.FromAddress(acc.Address.Hex()), common.Address{}, big.NewInt(0))
	deps := InvoicePayerDeps{
		InvoiceChan:               invoiceChan,
		PeerExchangeMessageSender: mockSender,
		ConsumerTotalsStorage:     totalsStorage,
		TimeTracker:               &tracker,
		EventBus:                  mocks.NewEventBus(),
		ChainID:                   1,
		Ks:                        ks,
		AddressProvider:           &mockAddressProvider{},
		Identity:                  identity.FromAddress(acc.Address.Hex()),
		Peer:                      identity.FromAddress("0x441Da57A51e42DAB7Daf55909Af93A9b00eEF23C"),
		AgreedPrice:               *market.NewPrice(600, 0),
	}
	InvoicePayer := NewInvoicePayer(deps)

	mockInvoice := crypto.Invoice{
		AgreementID:    big.NewInt(1),
		AgreementTotal: big.NewInt(0),
		TransactorFee:  big.NewInt(0),
		Hashlock:       "0x441Da57A51e42DAB7Daf55909Af93A9b00eEF23C",
		Provider:       deps.Peer.Address,
	}

	testDone := make(chan struct{})

	defer InvoicePayer.Stop()
	go func() {
		err := InvoicePayer.Start()
		assert.Nil(t, err)
		testDone <- struct{}{}
	}()

	invoiceChan <- mockInvoice

	exchangeMessage := <-mockSender.chanToWriteTo
	InvoicePayer.Stop()
	addr, err := exchangeMessage.RecoverConsumerIdentity()
	assert.Nil(t, err)

	assert.Equal(t, acc.Address.Hex(), addr.Hex())

	<-testDone
}

func Test_InvoicePayer_BubblesErrors(t *testing.T) {
	dir, err := os.MkdirTemp("", "exchange_message_tracker_test")
	assert.Nil(t, err)
	defer os.RemoveAll(dir)

	ks := identity.NewMockKeystore()
	acc, err := ks.NewAccount("")
	assert.Nil(t, err)

	mockSender := &MockPeerExchangeMessageSender{
		chanToWriteTo: make(chan crypto.ExchangeMessage, 10),
	}

	invoiceChan := make(chan crypto.Invoice)
	bolt, err := boltdb.NewStorage(dir)
	assert.Nil(t, err)
	defer bolt.Close()

	tracker := session.NewTracker(mbtime.Now)
	totalsStorage := NewConsumerTotalsStorage(eventbus.New())
	deps := InvoicePayerDeps{
		InvoiceChan:               invoiceChan,
		EventBus:                  mocks.NewEventBus(),
		PeerExchangeMessageSender: mockSender,
		ConsumerTotalsStorage:     totalsStorage,
		TimeTracker:               &tracker,
		Ks:                        ks,
		AddressProvider:           &mockAddressProvider{},
		Identity:                  identity.FromAddress(acc.Address.Hex()),
		Peer:                      identity.FromAddress("0x441Da57A51e42DAB7Daf55909Af93A9b00eEF23C"),
		AgreedPrice:               *market.NewPrice(600, 0),
	}
	InvoicePayer := NewInvoicePayer(deps)
	defer InvoicePayer.Stop()
	errChan := make(chan error)
	go func() { errChan <- InvoicePayer.Start() }()

	invoiceChan <- crypto.Invoice{}

	err = <-errChan
	assert.Error(t, err)
}

func TestInvoicePayer_isInvoiceOK(t *testing.T) {
	type fields struct {
		peer            identity.Identity
		timeTracker     timeTracker
		price           market.Price
		sessionPromised *big.Int
	}
	tests := []struct {
		name    string
		fields  fields
		invoice crypto.Invoice
		wantErr bool
	}{
		{
			name: "errors on invalid peer id",
			fields: fields{
				peer: identity.FromAddress("0x01"),
			},
			invoice: crypto.Invoice{
				Provider: "0x02",
			},
			wantErr: true,
		},
		{
			name: "errors on too large invoice",
			fields: fields{
				peer: identity.FromAddress("0x01"),
				timeTracker: &mockTimeTracker{
					timeToReturn: time.Minute,
				},
				price: *market.NewPrice(6000000, 0),
			},
			invoice: crypto.Invoice{
				TransactorFee:  big.NewInt(0),
				AgreementID:    big.NewInt(1),
				AgreementTotal: big.NewInt(150100),
				Provider:       "0x441Da57A51e42DAB7Daf55909Af93A9b00eEF23C",
			},
			wantErr: true,
		},
		{
			name: "accepts proper invoice",
			fields: fields{
				peer: identity.FromAddress("0x441Da57A51e42DAB7Daf55909Af93A9b00eEF23C"),
				timeTracker: &mockTimeTracker{
					timeToReturn: time.Minute,
				},
				price: *market.NewPrice(6000000, 0),
			},
			invoice: crypto.Invoice{
				TransactorFee:  big.NewInt(0),
				AgreementID:    big.NewInt(1),
				AgreementTotal: big.NewInt(100000),
				Provider:       "0x441Da57A51e42DAB7Daf55909Af93A9b00eEF23C",
			},
			wantErr: false,
		},
		{
			name: "errors on too large session total",
			fields: fields{
				peer: identity.FromAddress("0x441Da57A51e42DAB7Daf55909Af93A9b00eEF23C"),
				timeTracker: &mockTimeTracker{
					timeToReturn: time.Minute,
				},
				price:           *market.NewPrice(6000000, 0),
				sessionPromised: big.NewInt(100000),
			},
			invoice: crypto.Invoice{
				TransactorFee:  big.NewInt(0),
				AgreementID:    big.NewInt(1),
				AgreementTotal: big.NewInt(100000),
				Provider:       "0x441Da57A51e42DAB7Daf55909Af93A9b00eEF23C",
			},
			wantErr: true,
		},
		{
			name: "accepts proper session total",
			fields: fields{
				peer: identity.FromAddress("0x441Da57A51e42DAB7Daf55909Af93A9b00eEF23C"),
				timeTracker: &mockTimeTracker{
					timeToReturn: time.Minute,
				},
				price:           *market.NewPrice(6000000, 0),
				sessionPromised: big.NewInt(50000),
			},
			invoice: crypto.Invoice{
				TransactorFee:  big.NewInt(0),
				AgreementID:    big.NewInt(1),
				AgreementTotal: big.NewInt(50000),
				Provider:       "0x441Da57A51e42DAB7Daf55909Af93A9b00eEF23C",
			},
			wantErr: false,
		},
		{
			name: "errors on invalid amount",
			fields: fields{
				peer: identity.FromAddress("0x441Da57A51e42DAB7Daf55909Af93A9b00eEF23C"),
				timeTracker: &mockTimeTracker{
					timeToReturn: time.Minute,
				},
				price: *market.NewPrice(6000000, 0),
			},
			invoice: crypto.Invoice{
				TransactorFee:  big.NewInt(1),
				AgreementID:    big.NewInt(1),
				AgreementTotal: big.NewInt(100000),
				Provider:       "0x441Da57A51e42DAB7Daf55909Af93A9b00eEF23C",
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			emt := NewInvoicePayer(InvoicePayerDeps{
				TimeTracker: tt.fields.timeTracker,
				AgreedPrice: tt.fields.price,
				Peer:        tt.fields.peer,
			})
			if tt.fields.sessionPromised != nil {
				emt.sessionPromised = tt.fields.sessionPromised
			}
			if err := emt.isInvoiceOK(tt.invoice); (err != nil) != tt.wantErr {
				t.Errorf("InvoicePayer.isInvoiceOK() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestInvoicePayer_calculateAmountToPromise(t *testing.T) {
	type fields struct {
		peer                  identity.Identity
		lastInvoice           crypto.Invoice
		consumerTotalsStorage *mockConsumerTotalsStorage
	}
	tests := []struct {
		name          string
		fields        fields
		invoice       crypto.Invoice
		wantToPromise *big.Int
		wantPromised  *big.Int
		wantErr       bool
	}{
		{
			name: "bubbles totals storage errors",
			fields: fields{
				consumerTotalsStorage: &mockConsumerTotalsStorage{
					err: errors.New("explosions everywhere"),
				},
				lastInvoice: crypto.Invoice{
					AgreementID:    new(big.Int),
					AgreementTotal: new(big.Int),
					TransactorFee:  new(big.Int),
				},
			},
			invoice: crypto.Invoice{
				AgreementTotal: big.NewInt(0),
				AgreementID:    new(big.Int),
				TransactorFee:  new(big.Int),
			},
			wantErr:       true,
			wantToPromise: big.NewInt(0),
			wantPromised:  big.NewInt(0),
		},
		{
			name: "does not take an unknown total for zero",
			fields: fields{
				consumerTotalsStorage: &mockConsumerTotalsStorage{
					err: ErrNotFound,
				},
				lastInvoice: crypto.Invoice{
					AgreementID:    new(big.Int),
					AgreementTotal: new(big.Int),
					TransactorFee:  new(big.Int),
				},
			},
			invoice: crypto.Invoice{
				AgreementTotal: big.NewInt(10),
				AgreementID:    new(big.Int),
				TransactorFee:  new(big.Int),
			},
			wantErr:       true,
			wantToPromise: big.NewInt(0),
			wantPromised:  big.NewInt(0),
		},
		{
			name: "starts from zero if that is the known total",
			fields: fields{
				consumerTotalsStorage: &mockConsumerTotalsStorage{
					res: new(big.Int),
				},
				lastInvoice: crypto.Invoice{
					AgreementID:    new(big.Int),
					AgreementTotal: new(big.Int),
					TransactorFee:  new(big.Int),
				},
			},
			invoice: crypto.Invoice{
				AgreementTotal: big.NewInt(10),
				AgreementID:    new(big.Int),
				TransactorFee:  new(big.Int),
			},
			wantErr:       false,
			wantPromised:  big.NewInt(0),
			wantToPromise: big.NewInt(10),
		},
		{
			name: "calculates correctly with different grand total",
			fields: fields{
				consumerTotalsStorage: &mockConsumerTotalsStorage{
					res: big.NewInt(100),
				},
				lastInvoice: crypto.Invoice{
					AgreementID:    new(big.Int),
					AgreementTotal: new(big.Int),
					TransactorFee:  new(big.Int),
				},
			},
			invoice: crypto.Invoice{
				AgreementTotal: big.NewInt(10),
				AgreementID:    new(big.Int),
				TransactorFee:  new(big.Int),
			},
			wantErr:       false,
			wantPromised:  big.NewInt(100),
			wantToPromise: big.NewInt(110),
		},
		{
			name: "calculates correctly with previous invoice",
			fields: fields{
				lastInvoice: crypto.Invoice{
					AgreementID:    big.NewInt(111),
					AgreementTotal: big.NewInt(111),
					TransactorFee:  big.NewInt(0),
				},
				consumerTotalsStorage: &mockConsumerTotalsStorage{
					res: big.NewInt(100),
				},
			},
			invoice: crypto.Invoice{
				AgreementID:    big.NewInt(111),
				AgreementTotal: big.NewInt(120),
				TransactorFee:  big.NewInt(0),
			},
			wantErr:       false,
			wantPromised:  big.NewInt(100),
			wantToPromise: big.NewInt(109),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			emt := &InvoicePayer{
				deps: InvoicePayerDeps{
					ConsumerTotalsStorage: tt.fields.consumerTotalsStorage,
					Peer:                  tt.fields.peer,
				},
			}
			emt.lastInvoice = tt.fields.lastInvoice
			gotToPromise, gotPromised, err := emt.calculateAmountToPromise(tt.invoice)
			if (err != nil) != tt.wantErr {
				t.Errorf("InvoicePayer.calculateAmountToPromise() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if gotToPromise.Cmp(tt.wantToPromise) != 0 {
				t.Errorf("InvoicePayer.calculateAmountToPromise() gotToPromise = %v, want %v", gotToPromise, tt.wantToPromise)
			}
			if gotPromised.Cmp(tt.wantPromised) != 0 {
				t.Errorf("InvoicePayer.calculateAmountToPromise() gotPromised = %v, want %v", gotPromised, tt.wantPromised)
			}
		})
	}
}

func TestInvoicePayer_issueExchangeMessage_publishesEvents(t *testing.T) {
	ks := identity.NewMockKeystore()
	acc, err := ks.NewAccount("")
	assert.Nil(t, err)

	err = ks.Unlock(acc, "")
	assert.Nil(t, err)

	peerID := identity.FromAddress("0x01")

	mp := &mockPublisher{
		publicationChan: make(chan testEvent, 10),
	}
	emt := &InvoicePayer{
		deps: InvoicePayerDeps{
			PeerExchangeMessageSender: &MockPeerExchangeMessageSender{
				chanToWriteTo: make(chan crypto.ExchangeMessage, 10),
			},
			ConsumerTotalsStorage: &mockConsumerTotalsStorage{
				res: big.NewInt(0),
				bus: mp,
			},
			Ks:        ks,
			EventBus:  mp,
			Identity:  identity.FromAddress(acc.Address.Hex()),
			Peer:      peerID,
			ChainID:   1,
			SessionID: "someid",
		},
	}
	emt.lastInvoice = crypto.Invoice{
		AgreementID:    new(big.Int),
		AgreementTotal: big.NewInt(10),
		TransactorFee:  new(big.Int),
	}
	err = emt.issueExchangeMessage(crypto.Invoice{
		AgreementTotal: big.NewInt(15),
		AgreementID:    big.NewInt(0),
		Hashlock:       "0x441Da57A51e42DAB7Daf55909Af93A9b00eEF23C",
		TransactorFee:  new(big.Int),
	})
	assert.NoError(t, err)

	// The total is published in the background, so the events have no fixed order.
	published := make(map[string]interface{})
	for i := 0; i < 2; i++ {
		ev := <-mp.publicationChan
		published[ev.name] = ev.value
	}
	assert.EqualValues(t, event.AppEventInvoicePaid{
		ConsumerID: emt.deps.Identity,
		Invoice: crypto.Invoice{
			AgreementTotal: big.NewInt(15),
			AgreementID:    big.NewInt(0),
			TransactorFee:  new(big.Int),
			Hashlock:       "0x441Da57A51e42DAB7Daf55909Af93A9b00eEF23C",
		},
		SessionID: emt.deps.SessionID,
	}, published[event.AppTopicInvoicePaid])
	assert.EqualValues(t, event.AppEventGrandTotalChanged{
		ChainID:    1,
		ConsumerID: emt.deps.Identity,
		Current:    big.NewInt(5),
	}, published[event.AppTopicGrandTotalChanged])
}

func newTotalsTestPayer(t *testing.T, total int64) (*InvoicePayer, *ConsumerTotalsStorage) {
	ks := identity.NewMockKeystore()
	acc, err := ks.NewAccount("")
	assert.NoError(t, err)
	assert.NoError(t, ks.Unlock(acc, ""))

	consumer := identity.FromAddress(acc.Address.Hex())
	totals := NewConsumerTotalsStorage(eventbus.New())
	assert.NoError(t, totals.Store(1, consumer, common.Address{}, big.NewInt(total)))

	return &InvoicePayer{
		deps: InvoicePayerDeps{
			PeerExchangeMessageSender: &MockPeerExchangeMessageSender{},
			ConsumerTotalsStorage:     totals,
			Ks:                        ks,
			EventBus:                  mocks.NewEventBus(),
			Identity:                  consumer,
			ChainID:                   1,
		},
		lastInvoice: crypto.Invoice{AgreementID: new(big.Int), AgreementTotal: new(big.Int), TransactorFee: new(big.Int)},
	}, totals
}

func totalsTestInvoice(amount int64) crypto.Invoice {
	return crypto.Invoice{
		AgreementTotal: big.NewInt(amount),
		AgreementID:    new(big.Int),
		TransactorFee:  new(big.Int),
		Hashlock:       "0x441Da57A51e42DAB7Daf55909Af93A9b00eEF23C",
	}
}

func assertPayerTotal(t *testing.T, payer *InvoicePayer, expected int64) {
	t.Helper()
	total, err := payer.deps.ConsumerTotalsStorage.Get(1, payer.deps.Identity, common.Address{})
	assert.NoError(t, err)
	assert.EqualValues(t, expected, total.Int64())
}

// Hermes may know about the promise as soon as it is sent. If the total was loaded from there
// before the payer has raised it, the amount would count twice.
func TestInvoicePayer_issueExchangeMessage_raisesTotalBeforeSending(t *testing.T) {
	payer, totals := newTotalsTestPayer(t, 100)
	sent := false
	payer.deps.PeerExchangeMessageSender = exchangeMessageSenderFunc(func(msg crypto.ExchangeMessage) error {
		sent = true
		assert.EqualValues(t, 115, msg.Promise.Amount.Int64())
		return totals.Store(1, payer.deps.Identity, common.Address{}, msg.Promise.Amount)
	})

	assert.NoError(t, payer.issueExchangeMessage(totalsTestInvoice(15)))

	assert.True(t, sent)
	assertPayerTotal(t, payer, 115)
}

// Hermes rejects a promise that does not continue from the latest total.
func TestInvoicePayer_issueExchangeMessage_signsAgainIfTotalChanges(t *testing.T) {
	payer, totals := newTotalsTestPayer(t, 100)
	raises := []int64{300, 400}
	signer := payer.deps.Ks
	payer.deps.Ks = hashSignerFunc(func(a accounts.Account, hash []byte) ([]byte, error) {
		if len(raises) > 0 {
			assert.NoError(t, totals.Store(1, payer.deps.Identity, common.Address{}, big.NewInt(raises[0])))
			raises = raises[1:]
		}
		return signer.SignHash(a, hash)
	})
	var sent []int64
	payer.deps.PeerExchangeMessageSender = exchangeMessageSenderFunc(func(msg crypto.ExchangeMessage) error {
		assert.True(t, msg.Promise.IsPromiseValid(payer.deps.Identity.ToCommonAddress()))
		sent = append(sent, msg.Promise.Amount.Int64())
		return nil
	})

	assert.NoError(t, payer.issueExchangeMessage(totalsTestInvoice(15)))

	assert.Equal(t, []int64{415}, sent)
	assertPayerTotal(t, payer, 415)
}

func TestInvoicePayer_issueExchangeMessage_parallelSessions(t *testing.T) {
	const sessions, payment = 20, 15
	first, _ := newTotalsTestPayer(t, 100)

	var lock sync.Mutex
	promised := make(map[int64]bool)
	first.deps.PeerExchangeMessageSender = exchangeMessageSenderFunc(func(msg crypto.ExchangeMessage) error {
		lock.Lock()
		defer lock.Unlock()
		promised[msg.Promise.Amount.Int64()] = true
		return nil
	})

	var wg sync.WaitGroup
	for i := 0; i < sessions; i++ {
		payer := &InvoicePayer{deps: first.deps, lastInvoice: first.lastInvoice}
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.NoError(t, payer.issueExchangeMessage(totalsTestInvoice(payment)))
		}()
	}
	wg.Wait()

	// Every promise continues from another one.
	for i := int64(1); i <= sessions; i++ {
		assert.True(t, promised[100+i*payment], "nobody promised %d", 100+i*payment)
	}
	assertPayerTotal(t, first, 100+sessions*payment)
}

func TestInvoicePayer_issueExchangeMessage_sendsNothingWithoutTotal(t *testing.T) {
	payer, _ := newTotalsTestPayer(t, 100)
	payer.deps.ConsumerTotalsStorage = NewConsumerTotalsStorage(eventbus.New())
	payer.deps.PeerExchangeMessageSender = exchangeMessageSenderFunc(func(crypto.ExchangeMessage) error {
		t.Error("sent a promise without knowing the total")
		return nil
	})

	assert.ErrorIs(t, payer.issueExchangeMessage(totalsTestInvoice(15)), ErrNotFound)
}

type hashSignerFunc func(accounts.Account, []byte) ([]byte, error)

func (f hashSignerFunc) SignHash(a accounts.Account, hash []byte) ([]byte, error) { return f(a, hash) }

type exchangeMessageSenderFunc func(crypto.ExchangeMessage) error

func (f exchangeMessageSenderFunc) Send(msg crypto.ExchangeMessage) error { return f(msg) }

func TestInvoicePayer_issueExchangeMessage(t *testing.T) {
	ks := identity.NewMockKeystore()
	acc, err := ks.NewAccount("")
	assert.Nil(t, err)

	err = ks.Unlock(acc, "")
	assert.Nil(t, err)

	peerID := identity.FromAddress("0x01")

	type fields struct {
		peerExchangeMessageSender *MockPeerExchangeMessageSender
		keystore                  hashSigner
		identity                  identity.Identity
		peer                      identity.Identity
		lastInvoice               crypto.Invoice
		consumerTotalsStorage     *mockConsumerTotalsStorage
	}
	type args struct {
		invoice crypto.Invoice
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		wantErr bool
		wantMsg *crypto.ExchangeMessage
	}{
		{
			name: "bubbles exchange message creation errors",
			fields: fields{
				identity: identity.FromAddress(""),
				peer:     peerID,
				keystore: ks,
				peerExchangeMessageSender: &MockPeerExchangeMessageSender{
					chanToWriteTo: make(chan crypto.ExchangeMessage, 10),
				},
				consumerTotalsStorage: &mockConsumerTotalsStorage{
					res: new(big.Int),
					bus: eventbus.New(),
				},
				lastInvoice: crypto.Invoice{
					AgreementTotal: big.NewInt(0),
					AgreementID:    big.NewInt(0),
					TransactorFee:  big.NewInt(0),
				},
			},
			wantErr: true,
			args: args{
				invoice: crypto.Invoice{
					AgreementTotal: big.NewInt(15),
					AgreementID:    big.NewInt(0),
					TransactorFee:  big.NewInt(0),
					Hashlock:       "0x441Da57A51e42DAB7Daf55909Af93A9b00eEF23C",
				},
			},
		},
		{
			name: "ignores sending errors",
			fields: fields{
				identity: identity.FromAddress(acc.Address.Hex()),
				peer:     peerID,
				keystore: ks,
				peerExchangeMessageSender: &MockPeerExchangeMessageSender{
					chanToWriteTo: make(chan crypto.ExchangeMessage, 10),
					mockError:     errors.New("explosions everywhere"),
				},
				consumerTotalsStorage: &mockConsumerTotalsStorage{
					res: new(big.Int),
					bus: eventbus.New(),
				},
				lastInvoice: crypto.Invoice{
					AgreementTotal: big.NewInt(0),
					AgreementID:    big.NewInt(0),
					TransactorFee:  big.NewInt(0),
				},
			},
			wantErr: false,
			args: args{
				invoice: crypto.Invoice{
					AgreementTotal: big.NewInt(15),
					AgreementID:    big.NewInt(0),
					TransactorFee:  big.NewInt(0),
					Hashlock:       "0x441Da57A51e42DAB7Daf55909Af93A9b00eEF23C",
				},
			},
		},
		{
			name: "sends exchange message",
			fields: fields{
				identity: identity.FromAddress(acc.Address.Hex()),
				peer:     peerID,
				keystore: ks,
				peerExchangeMessageSender: &MockPeerExchangeMessageSender{
					chanToWriteTo: make(chan crypto.ExchangeMessage, 10),
				},
				consumerTotalsStorage: &mockConsumerTotalsStorage{
					bus: eventbus.New(),
					res: new(big.Int),
				},
				lastInvoice: crypto.Invoice{
					AgreementTotal: big.NewInt(0),
					AgreementID:    big.NewInt(0),
					TransactorFee:  big.NewInt(0),
				},
			},
			args: args{
				invoice: crypto.Invoice{
					AgreementTotal: big.NewInt(15),
					AgreementID:    big.NewInt(0),
					TransactorFee:  big.NewInt(0),
					Hashlock:       "0x441Da57A51e42DAB7Daf55909Af93A9b00eEF23C",
				},
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			emt := &InvoicePayer{
				deps: InvoicePayerDeps{
					PeerExchangeMessageSender: tt.fields.peerExchangeMessageSender,
					ConsumerTotalsStorage:     tt.fields.consumerTotalsStorage,
					Peer:                      tt.fields.peer,
					Ks:                        tt.fields.keystore,
					Identity:                  tt.fields.identity,
					EventBus:                  mocks.NewEventBus(),
				},
			}
			emt.lastInvoice = tt.fields.lastInvoice
			if err := emt.issueExchangeMessage(tt.args.invoice); (err != nil) != tt.wantErr {
				t.Errorf("InvoicePayer.issueExchangeMessage() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantMsg != nil {
				errMsg := "InvoicePayer.issueExchangeMessage() error"
				msg := <-tt.fields.peerExchangeMessageSender.chanToWriteTo
				assert.True(t, len(msg.Signature) > 0, errMsg)
				assert.True(t, len(msg.Promise.Signature) > 0, errMsg)
				assert.Equal(t, tt.fields.peer, msg.Provider, errMsg)
				assert.Equal(t, tt.args.invoice.AgreementTotal, msg.AgreementTotal, errMsg)
				assert.Equal(t, tt.args.invoice.AgreementTotal, msg.Promise.Amount, errMsg)
				assert.Equal(t, tt.args.invoice.Hashlock, msg.Promise.Hashlock, errMsg)
			}
		})
	}
}

type mockConsumerTotalsStorage struct {
	res     *big.Int
	resLock sync.Mutex
	bus     eventbus.Publisher

	err        error
	calledWith *big.Int
}

func (mcts *mockConsumerTotalsStorage) Store(chainID int64, id identity.Identity, hermesID common.Address, amount *big.Int) error {
	mcts.calledWith = amount
	if mcts.bus != nil {
		go mcts.bus.Publish(event.AppTopicGrandTotalChanged, event.AppEventGrandTotalChanged{
			ChainID:    chainID,
			Current:    amount,
			HermesID:   hermesID,
			ConsumerID: id,
		})
	}
	return nil
}

func (mcts *mockConsumerTotalsStorage) CompareAndSwap(chainID int64, id identity.Identity, hermesID common.Address, old, amount *big.Int) (bool, error) {
	mcts.calledWith = amount
	if mcts.bus != nil {
		go mcts.bus.Publish(event.AppTopicGrandTotalChanged, event.AppEventGrandTotalChanged{
			ChainID:    chainID,
			Current:    amount,
			HermesID:   hermesID,
			ConsumerID: id,
		})
	}
	return mcts.err == nil, mcts.err
}

func (mcts *mockConsumerTotalsStorage) Get(chainID int64, id identity.Identity, hermesID common.Address) (*big.Int, error) {
	mcts.resLock.Lock()
	defer mcts.resLock.Unlock()
	return mcts.res, mcts.err
}

type mockTimeTracker struct {
	timeToReturn time.Duration
}

func (mtt *mockTimeTracker) StartTracking() {

}
func (mtt *mockTimeTracker) Elapsed() time.Duration {
	return mtt.timeToReturn
}

func Test_estimateInvoiceTolerance(t *testing.T) {
	type args struct {
		elapsed     time.Duration
		transferred DataTransferred
	}
	tests := []struct {
		name string
		args args
		want float64
	}{
		{"Zero time, zero data",
			args{
				0 * time.Second,
				DataTransferred{0, 0}},
			3},

		{"1 sec, 0 bytes",
			args{
				1 * time.Second,
				DataTransferred{0, 0}},
			1.6109756097560976},

		{"1 sec, 2 000 bytes",
			args{
				1 * time.Second,
				DataTransferred{1000, 1000}},
			1.6100149009391526},

		{"1 sec, 2 000 000 bytes",
			args{
				1 * time.Second,
				DataTransferred{1000000, 1000000}},
			1.6246823767314633},

		{"1 sec, 20 000 000 bytes",
			args{
				1 * time.Second,
				DataTransferred{10000000, 10000000}},
			1.7396867763477881},

		{"1 sec, 200 000 000 bytes",
			args{
				1 * time.Second,
				DataTransferred{100000000, 100000000}},
			2.2084123020547852},

		{"2 min, 0 bytes",
			args{
				2 * time.Minute,
				DataTransferred{0, 0}},
			1.4443089430894309},

		{"2 min, 2 000 bytes",
			args{
				2 * time.Minute,
				DataTransferred{1000, 1000}},
			1.4433334575096612},

		{"2 min, 2 000 000 bytes",
			args{
				2 * time.Minute,
				DataTransferred{1000000, 1000000}},
			1.4434574942587659},

		{"2 min, 20 000 000 bytes",
			args{
				2 * time.Minute,
				DataTransferred{10000000, 10000000}},
			1.4445735567021262},

		{"2 min, 200 000 000 bytes",
			args{
				2 * time.Minute,
				DataTransferred{100000000, 100000000}},
			1.455598661303886},

		{"20 min, 0 bytes",
			args{
				20 * time.Minute,
				DataTransferred{0, 0}},
			1.1585946573751453},

		{"20 min, 2 000 bytes",
			args{
				20 * time.Minute,
				DataTransferred{1000, 1000}},
			1.1576190600366817},

		{"20 min, 2 000 000 bytes",
			args{
				20 * time.Minute,
				DataTransferred{1000000, 1000000}},
			1.1576314650991801},

		{"20 min, 20 000 000 bytes",
			args{
				20 * time.Minute,
				DataTransferred{10000000, 10000000}},
			1.15774320854448},

		{"20 min, 200 000 000 bytes",
			args{
				20 * time.Minute,
				DataTransferred{100000000, 100000000}},
			1.1588592709878404},

		{"200 min, 200 000 000 bytes",
			args{
				200 * time.Minute,
				DataTransferred{100000000, 100000000}},
			1.115099285303542},

		{"1 min, 200 000 000 bytes",
			args{
				1 * time.Minute,
				DataTransferred{50000000, 50000000}},
			1.6222653279705525},

		{"1 min, 2 000 000 000 bytes",
			args{
				1 * time.Minute,
				DataTransferred{100000000, 100000000}},
			1.6342334250351986},

		{"1 min, 20 000 000 000 bytes",
			args{
				1 * time.Minute,
				DataTransferred{1000000000, 1000000000}},
			1.8089443281831476},

		{"10 min, 20 000 000 000 bytes",
			args{
				10 * time.Minute,
				DataTransferred{1000000000, 1000000000}},
			1.2251425159442896},

		{"6 hours, 20 000 000 000 bytes",
			args{
				6 * time.Hour,
				DataTransferred{1000000000, 1000000000}},
			1.1134594760857283},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := estimateInvoiceTolerance(tt.args.elapsed, tt.args.transferred); got != tt.want {
				t.Errorf("estimateInvoiceTolerance() = %v, want %v", got, tt.want)
			}
		})
	}
}
