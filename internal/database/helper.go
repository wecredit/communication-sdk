package database

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/wecredit/communication-sdk/sdk/utils"
	"github.com/wecredit/communication-sdk/sdk/variables"
	"gorm.io/gorm"
)

const auditInsertTimeout = 2 * time.Second

// auditInsertSlots caps in-flight audit inserts at the Core pool size so a
// slow database cannot pile up goroutines or extra connections.
// ConfigureAuditInsertSlots replaces this during ZapCash v1 pool setup.
var auditInsertSlots = make(chan struct{}, defaultZapCashV1MaxOpenConns)

// ConfigureAuditInsertSlots sizes the in-flight audit cap to the Core pool.
// Call it once at startup, before InsertRow.
func ConfigureAuditInsertSlots(maxOpen int) {
	if maxOpen < 1 {
		maxOpen = defaultZapCashV1MaxOpenConns
	}
	auditInsertSlots = make(chan struct{}, maxOpen)
}

var (
	commInputOutputWriteWeCredit string
	commInputOutputWriteZapCash  string
	commInputOutputWriteTrustfin string
	zapCashV1InputOutputWrite    string
)

// SetChannelAuditFlags stores the Input/Output write toggles. config calls this
// at startup so this package does not import config.
func SetChannelAuditFlags(weCreditFlag, zapCashFlag, trustfinFlag, v1Flag string) {
	commInputOutputWriteWeCredit = weCreditFlag
	commInputOutputWriteZapCash = zapCashFlag
	commInputOutputWriteTrustfin = trustfinFlag
	zapCashV1InputOutputWrite = v1Flag
}

// ChannelAuditFlags returns the Input/Output write toggles currently in effect.
func ChannelAuditFlags() (weCreditFlag, zapCashFlag, trustfinFlag, v1Flag string) {
	return commInputOutputWriteWeCredit, commInputOutputWriteZapCash, commInputOutputWriteTrustfin, zapCashV1InputOutputWrite
}

// AuditInsertSlotCap is the in-flight audit insert limit.
func AuditInsertSlotCap() int {
	return cap(auditInsertSlots)
}

// EnqueueAuditInsert starts one audit write without waiting.
// It returns false when every slot is already in use.
func EnqueueAuditInsert(write func()) bool {
	return enqueueAuditInsert(write)
}

// CommWriteEnabled reports whether this client still inserts channel
// Input/Output rows into the communication database. WeCredit and ZapCash
// stop only when their flag, trimmed, equals "false" in any case. Any other
// value, including missing, keeps writing. Other clients always write.
func CommWriteEnabled(client, weCreditFlag, zapCashFlag string) bool {
	switch strings.ToLower(strings.TrimSpace(client)) {
	case variables.WeCredit:
		return !flagIsFalse(weCreditFlag)
	case variables.ZapCash:
		return !flagIsFalse(zapCashFlag)
	case variables.TrustFin:
		return !flagIsFalse(commInputOutputWriteTrustfin)
	default:
		return true
	}
}

// ZapCashV1WriteEnabled is on only when the flag, trimmed, equals "true"
// in any case.
func ZapCashV1WriteEnabled(flag string) bool {
	return strings.EqualFold(strings.TrimSpace(flag), "true")
}

// ChannelAuditDestinations chooses the communication database and Core.
// Core applies only to ZapCash.
func ChannelAuditDestinations(client, weCreditFlag, zapCashFlag, v1Flag string) (writeComm, writeCore bool) {
	writeComm = CommWriteEnabled(client, weCreditFlag, zapCashFlag)
	writeCore = strings.EqualFold(strings.TrimSpace(client), variables.ZapCash) && ZapCashV1WriteEnabled(v1Flag)
	return writeComm, writeCore
}

func flagIsFalse(flag string) bool {
	return strings.EqualFold(strings.TrimSpace(flag), "false")
}

// RunChannelAuditInsert runs one audit insert. A real error is logged and
// swallowed so the provider send, SQS ACK, and API response continue.
// A nil insert is a silent skip.
func RunChannelAuditInsert(client, table string, insert func() error) {
	if insert == nil {
		return
	}
	if err := insert(); err != nil {
		utils.Error(fmt.Errorf("audit_insert_failed client=%s table=%s: %v", strings.TrimSpace(client), strings.TrimSpace(table), err))
	}
}

// InsertRow writes one channel Input/Output row to each enabled destination.
// The insert runs in the background, so a slow or unreachable audit database
// does not hold the API response or the SQS acknowledgement. A disabled toggle
// or a nil pool is a silent skip. Callers that run inside nurture must still
// require DBtechWrite != nil before calling this, so that process does not insert.
func InsertRow(client, table string, row map[string]interface{}) {
	writeComm, writeCore := ChannelAuditDestinations(
		client,
		commInputOutputWriteWeCredit,
		commInputOutputWriteZapCash,
		zapCashV1InputOutputWrite,
	)
	commDB := DBtechWrite
	coreDB := DBZapCashV1
	if (!writeComm || commDB == nil) && (!writeCore || coreDB == nil) {
		return
	}
	copied := copyAuditRow(row)
	if !enqueueAuditInsert(func() {
		if writeComm && commDB != nil {
			RunChannelAuditInsert(client, table, func() error {
				return insertAuditWithTimeout(table, commDB, copied)
			})
		}
		if writeCore && coreDB != nil {
			RunChannelAuditInsert(client, table, func() error {
				return insertAuditWithTimeout(table, coreDB, copied)
			})
		}
	}) {
		utils.Error(fmt.Errorf("audit_insert_failed client=%s table=%s: audit insert busy", strings.TrimSpace(client), strings.TrimSpace(table)))
	}
}

// HoldSQSAckAfterAcceptedAudits is true when an accepted provider send failed
// either Input or Output channel audit. Callers must leave the SQS message so a
// redelivery can retry the missing insert after the claim is sealed.
func HoldSQSAckAfterAcceptedAudits(accepted bool, inputErr, outputErr error) bool {
	return accepted && (inputErr != nil || outputErr != nil)
}

// HasChannelAuditDestination reports whether a sync audit insert for this
// client would reach any enabled destination with an open pool.
func HasChannelAuditDestination(client string) bool {
	writeComm, writeCore := ChannelAuditDestinations(
		client,
		commInputOutputWriteWeCredit,
		commInputOutputWriteZapCash,
		zapCashV1InputOutputWrite,
	)
	return (writeComm && DBtechWrite != nil) || (writeCore && DBZapCashV1 != nil)
}

// InsertRowSync writes one channel audit row on the caller.
// A disabled destination or a nil pool is a success. A full slot or a database
// error is returned. ZapCash hold-ACK redelivery skips already-written sides via
// Redis audit flags (inputAuditWritten / outputAuditWritten), not SQL COUNT.
// PUSH uses InsertRowSync via writePushAuditsDurable so notes run only after a
// confirmed write. ZapCash RCS/WhatsApp/IVR accepted-send paths use this when
// Core async writers are off.
func InsertRowSync(client, table string, row map[string]interface{}) error {
	_, err := InsertRowSyncDetailed(client, table, row)
	return err
}

type AuditInsertResult struct {
	CommunicationWritten bool
	CoreWritten          bool
}

// InsertRowSyncDetailed reports which destination committed even when another
// enabled destination failed, allowing retries to skip the successful insert.
func InsertRowSyncDetailed(client, table string, row map[string]interface{}) (AuditInsertResult, error) {
	return insertRowSyncMissing(client, table, row, false, false)
}

// InsertRowSyncMissing retries only destinations whose audit marker is absent.
func InsertRowSyncMissing(client, table string, row map[string]interface{}, communicationDone, coreDone bool) (AuditInsertResult, error) {
	return insertRowSyncMissing(client, table, row, communicationDone, coreDone)
}

func insertRowSyncMissing(client, table string, row map[string]interface{}, communicationDone, coreDone bool) (AuditInsertResult, error) {
	writeComm, writeCore := ChannelAuditDestinations(
		client,
		commInputOutputWriteWeCredit,
		commInputOutputWriteZapCash,
		zapCashV1InputOutputWrite,
	)
	writeComm = writeComm && !communicationDone
	writeCore = writeCore && !coreDone
	commDB := DBtechWrite
	coreDB := DBZapCashV1
	if (!writeComm || commDB == nil) && (!writeCore || coreDB == nil) {
		return AuditInsertResult{}, nil
	}

	copied := copyAuditRow(row)
	select {
	case auditInsertSlots <- struct{}{}:
	default:
		return AuditInsertResult{}, fmt.Errorf("audit insert busy")
	}

	defer func() { <-auditInsertSlots }()

	var result AuditInsertResult
	var err error
	if writeComm && commDB != nil {
		if insertErr := insertAuditWithTimeout(table, commDB, copied); insertErr != nil {
			err = errors.Join(err, insertErr)
		} else {
			result.CommunicationWritten = true
		}
	}

	if writeCore && coreDB != nil {
		if insertErr := insertAuditWithTimeout(table, coreDB, copied); insertErr != nil {
			err = errors.Join(err, insertErr)
		} else {
			result.CoreWritten = true
		}
	}

	return result, err
}

func insertAuditWithTimeout(table string, db *gorm.DB, row map[string]interface{}) error {
	ctx, cancel := context.WithTimeout(context.Background(), auditInsertTimeout)
	defer cancel()
	return InsertData(table, db.WithContext(ctx), row)
}

func copyAuditRow(row map[string]interface{}) map[string]interface{} {
	if row == nil {
		return nil
	}
	copied := make(map[string]interface{}, len(row))
	for key, value := range row {
		copied[key] = value
	}
	return copied
}

// enqueueAuditInsert starts write without waiting. It returns false when every
// slot is already in use.
func enqueueAuditInsert(write func()) bool {
	if write == nil {
		return false
	}
	select {
	case auditInsertSlots <- struct{}{}:
	default:
		return false
	}
	go func() {
		defer func() { <-auditInsertSlots }()
		defer func() {
			if recovered := recover(); recovered != nil {
				utils.Error(fmt.Errorf("audit_insert_failed: %v", recovered))
			}
		}()
		write()
	}()
	return true
}

// WillWrite reports whether InsertRow would attempt at least one insert for
// this client with the current flags and pools.
func WillWrite(client string) bool {
	writeComm, writeCore := ChannelAuditDestinations(
		client,
		commInputOutputWriteWeCredit,
		commInputOutputWriteZapCash,
		zapCashV1InputOutputWrite,
	)
	if writeComm && DBtechWrite != nil {
		return true
	}
	return writeCore && DBZapCashV1 != nil
}
