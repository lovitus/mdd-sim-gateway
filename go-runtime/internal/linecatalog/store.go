package linecatalog

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/hosted"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
	bolt "go.etcd.io/bbolt"
)

var (
	metadataBucket                   = []byte("metadata")
	linesBucket                      = []byte("lines")
	cardsBucket                      = []byte("cards")
	runtimeIntentsBucket             = []byte("runtime_intents")
	rawModemBindingsBucket           = []byte("raw_modem_bindings")
	imeiPoolEntriesBucket            = []byte("imei_pool_entries")
	imeiPoolValuesBucket             = []byte("imei_pool_values")
	pendingIMEIBindingsBucket        = []byte("imei_pending_card_bindings")
	lifecycleBucket                  = []byte("line_lifecycle")
	operationBucket                  = []byte("provision_operations_v1")
	deletionOperationBucket          = []byte("line_deletion_operations_v1")
	schemaKey                        = []byte("schema")
	revisionKey                      = []byte("revision")
	runtimeIntentRevisionKey         = []byte("runtime_intent_revision")
	rawModemRevisionKey              = []byte("raw_modem_revision")
	imeiPoolRevisionKey              = []byte("imei_pool_revision")
	importKey                        = []byte("legacy_import")
	operationDigestKey               = []byte("operation_digest_key")
	ErrNotFound                      = errors.New("line not found")
	ErrAlreadyExists                 = errors.New("line already exists")
	ErrCardInUse                     = errors.New("card identity belongs to another line")
	ErrRuntimeCardChanged            = errors.New("runtime intent card identity changed")
	ErrNotEmpty                      = errors.New("line catalog is not empty")
	ErrRevision                      = errors.New("line catalog revision does not match")
	ErrRawModemRevision              = errors.New("raw modem binding revision does not match")
	ErrRawModemBindingInUse          = errors.New("raw modem source binding belongs to another line")
	ErrIMEIBindingManaged            = errors.New("presentation IMEI is managed by the IMEI pool")
	ErrHardwareProvisionStateManaged = errors.New("hardware provision state is lifecycle managed")
	ErrHostOnly                      = errors.New("line is host_only and cannot be mutated remotely")
	ErrManagedOwnershipConflict      = errors.New("card or line is already owned by a core_managed line")
)

// HostedLineUpsert carries durable fields derived from a validated
// agentlink hosted_line_report. Transient liveness/expiry stay out of bbolt.
type HostedLineUpsert struct {
	CardID           string
	ProviderKind     string
	HostAgentID      string
	OwnerPrincipalID string
	DisplayName      string
	MSISDN           string
}

type ImportReceipt struct {
	SourceSHA256       string    `json:"source_sha256"`
	EgressSourceSHA256 string    `json:"egress_source_sha256,omitempty"`
	LineCount          int       `json:"line_count"`
	ImportedAt         time.Time `json:"imported_at"`
}

type Store struct {
	db       *bolt.DB
	onChange atomic.Pointer[func()]
}

func (store *Store) SetOnChange(fn func()) {
	if store == nil {
		return
	}
	if fn == nil {
		store.onChange.Store(nil)
		return
	}
	store.onChange.Store(&fn)
}

func (store *Store) notifyChanged() {
	if store == nil {
		return
	}
	if fn := store.onChange.Load(); fn != nil && *fn != nil {
		(*fn)()
	}
}

func Open(path string, timeout time.Duration) (*Store, error) {
	if !filepath.IsAbs(path) || timeout <= 0 {
		return nil, errors.New("invalid line catalog configuration")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
	}
	_, statErr := os.Stat(path)
	created := errors.Is(statErr, os.ErrNotExist)
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: timeout})
	if err != nil {
		return nil, fmt.Errorf("open line catalog: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	store := &Store{db: db}
	if err := store.initialize(); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	if created {
		if err := syncParentDirectory(filepath.Dir(path)); err != nil {
			return nil, errors.Join(err, db.Close())
		}
	}
	return store, nil
}

func (store *Store) initialize() error {
	return store.db.Update(func(transaction *bolt.Tx) error {
		metadata, err := transaction.CreateBucketIfNotExists(metadataBucket)
		if err != nil {
			return err
		}
		schema := metadata.Get(schemaKey)
		if schema == nil {
			if err := metadata.Put(schemaKey, uint64Bytes(SchemaVersion)); err != nil {
				return err
			}
		} else if bytesUint64(schema) != SchemaVersion {
			return fmt.Errorf("unsupported line catalog schema %d", bytesUint64(schema))
		}
		if _, err := transaction.CreateBucketIfNotExists(linesBucket); err != nil {
			return err
		}
		if _, err := transaction.CreateBucketIfNotExists(cardsBucket); err != nil {
			return err
		}
		if _, err := transaction.CreateBucketIfNotExists(runtimeIntentsBucket); err != nil {
			return err
		}
		if _, err := transaction.CreateBucketIfNotExists(rawModemBindingsBucket); err != nil {
			return err
		}
		if _, err := transaction.CreateBucketIfNotExists(imeiPoolEntriesBucket); err != nil {
			return err
		}
		if _, err := transaction.CreateBucketIfNotExists(imeiPoolValuesBucket); err != nil {
			return err
		}
		if _, err := transaction.CreateBucketIfNotExists(pendingIMEIBindingsBucket); err != nil {
			return err
		}
		if _, err := transaction.CreateBucketIfNotExists(lifecycleBucket); err != nil {
			return err
		}
		if _, err := transaction.CreateBucketIfNotExists(operationBucket); err != nil {
			return err
		}
		if _, err := transaction.CreateBucketIfNotExists(deletionOperationBucket); err != nil {
			return err
		}
		if metadata.Get(revisionKey) == nil {
			key, _ := transaction.Bucket(linesBucket).Cursor().First()
			if key != nil {
				return errors.New("line catalog revision is missing")
			}
			if err := metadata.Put(revisionKey, uint64Bytes(1)); err != nil {
				return err
			}
		}
		if metadata.Get(runtimeIntentRevisionKey) == nil {
			if err := metadata.Put(runtimeIntentRevisionKey, uint64Bytes(1)); err != nil {
				return err
			}
		}
		if metadata.Get(rawModemRevisionKey) == nil {
			if err := metadata.Put(rawModemRevisionKey, uint64Bytes(1)); err != nil {
				return err
			}
		}
		if metadata.Get(imeiPoolRevisionKey) == nil {
			if err := metadata.Put(imeiPoolRevisionKey, uint64Bytes(1)); err != nil {
				return err
			}
		}
		if key := metadata.Get(operationDigestKey); key == nil {
			value := make([]byte, 32)
			if _, err := rand.Read(value); err != nil {
				return err
			}
			if err := metadata.Put(operationDigestKey, value); err != nil {
				return err
			}
		} else if len(key) != 32 {
			return errors.New("line catalog operation digest key is invalid")
		}
		return nil
	})
}

// SecretOperationDigest creates a stable keyed digest without persisting or
// exposing low-entropy credentials such as SIM PIN values.
func (store *Store) SecretOperationDigest(domain string, payload []byte) (string, error) {
	if store == nil || store.db == nil || domain == "" || len(payload) == 0 {
		return "", errors.New("invalid secret operation digest request")
	}
	var digest string
	err := store.db.View(func(transaction *bolt.Tx) error {
		key := transaction.Bucket(metadataBucket).Get(operationDigestKey)
		if len(key) != 32 {
			return errors.New("line catalog operation digest key is unavailable")
		}
		mac := hmac.New(sha256.New, key)
		_, _ = mac.Write([]byte(domain))
		_, _ = mac.Write([]byte{0})
		_, _ = mac.Write(payload)
		digest = hex.EncodeToString(mac.Sum(nil))
		return nil
	})
	return digest, err
}

func (store *Store) Close() error {
	if store == nil || store.db == nil {
		return nil
	}
	return store.db.Close()
}

func (store *Store) Put(input Line) (Line, error) {
	line, _, err := store.put(input, nil, false)
	return line, err
}

func (store *Store) PutExpected(input Line, expectedRevision uint64) (Line, uint64, error) {
	return store.put(input, &expectedRevision, false)
}

// PutExpectedManaged is the public catalog mutation contract. Presentation
// IMEI is intentionally excluded: it can only change through the atomic IMEI
// pool bind/unbind transaction. Internal bootstrap and import paths retain the
// existing direct store methods for observed-device defaults and legacy data.
func (store *Store) PutExpectedManaged(input Line, expectedRevision uint64) (Line, uint64, error) {
	return store.put(input, &expectedRevision, true)
}

// CreateExpected inserts a new line only when both the catalog revision and
// the generated line identity are still unused. Unlike PutExpected it can
// never turn a bootstrap request into an update of an existing line.
func (store *Store) CreateExpected(input Line, expectedRevision uint64) (Line, uint64, error) {
	line := cloneLine(input)
	if line.IsHostOnly() {
		return Line{}, 0, ErrHostOnly
	}
	if err := line.normalizeAndValidate(); err != nil {
		return Line{}, 0, err
	}
	var revision uint64
	err := store.db.Update(func(transaction *bolt.Tx) error {
		lines, cards := transaction.Bucket(linesBucket), transaction.Bucket(cardsBucket)
		metadata := transaction.Bucket(metadataBucket)
		revision = bytesUint64(metadata.Get(revisionKey))
		if revision != expectedRevision {
			return ErrRevision
		}
		if lines.Get([]byte(line.ID)) != nil {
			return ErrAlreadyExists
		}
		if deleted, err := deletedLineIdentity(transaction.Bucket(deletionOperationBucket), line.ID); err != nil {
			return err
		} else if deleted {
			return ErrAlreadyExists
		}
		if err := ensureCardAvailableForManaged(lines, cards, line.CardID); err != nil {
			return err
		}
		if err := consumePendingIMEI(transaction, &line, false); err != nil {
			return err
		}
		payload, err := json.Marshal(line)
		if err != nil {
			return err
		}
		if err := lines.Put([]byte(line.ID), payload); err != nil {
			return err
		}
		if err := cards.Put([]byte(line.CardID), []byte(line.ID)); err != nil {
			return err
		}
		revision++
		return metadata.Put(revisionKey, uint64Bytes(revision))
	})
	if err == nil {
		store.notifyChanged()
	}
	return cloneLine(line), revision, err
}

// CreateExpectedWithOperation atomically creates a line and records the
// catalog-committed operation receipt in the same bbolt transaction. It does
// not execute Provider, Agent, or runtime work.
func (store *Store) CreateExpectedWithOperation(input Line, expectedRevision uint64, receipt OperationReceipt) (Line, OperationReceipt, error) {
	line := cloneLine(input)
	if line.IsHostOnly() {
		return Line{}, OperationReceipt{}, ErrHostOnly
	}
	if err := line.normalizeAndValidate(); err != nil {
		return Line{}, OperationReceipt{}, err
	}
	if receipt.State != OperationPrepared || receipt.ExpectedCatalogRevision != expectedRevision ||
		receipt.LineID != line.ID || receipt.CardID != line.CardID {
		return Line{}, OperationReceipt{}, errors.New("operation does not match line creation")
	}
	if err := receipt.Validate(); err != nil {
		return Line{}, OperationReceipt{}, err
	}
	var revision uint64
	err := store.db.Update(func(transaction *bolt.Tx) error {
		metadata := transaction.Bucket(metadataBucket)
		revision = bytesUint64(metadata.Get(revisionKey))
		if revision != expectedRevision {
			return ErrRevision
		}
		operations := transaction.Bucket(operationBucket)
		if operations.Get([]byte(receipt.OperationID)) != nil {
			return ErrOperationExists
		}
		lines, cards := transaction.Bucket(linesBucket), transaction.Bucket(cardsBucket)
		if lines.Get([]byte(line.ID)) != nil {
			return ErrAlreadyExists
		}
		if err := ensureCardAvailableForManaged(lines, cards, line.CardID); err != nil {
			return err
		}
		if err := consumePendingIMEI(transaction, &line, receipt.Kind != OperationClaim); err != nil {
			return err
		}
		linePayload, err := json.Marshal(line)
		if err != nil {
			return err
		}
		if err := lines.Put([]byte(line.ID), linePayload); err != nil {
			return err
		}
		if err := cards.Put([]byte(line.CardID), []byte(line.ID)); err != nil {
			return err
		}
		revision++
		receipt.State = OperationCatalogCommitted
		receipt.CommittedCatalogRevision = revision
		receipt.UpdatedAt = receipt.CreatedAt
		receiptPayload, err := json.Marshal(receipt)
		if err != nil {
			return err
		}
		if err := operations.Put([]byte(receipt.OperationID), receiptPayload); err != nil {
			return err
		}
		return metadata.Put(revisionKey, uint64Bytes(revision))
	})
	if err == nil {
		store.notifyChanged()
	}
	return cloneLine(line), receipt, err
}

// FinalizeReaderProvision promotes one exact disabled reader draft only when
// the catalog revision observed before the readback is still current. The
// successful receipt and catalog revision commit atomically; a concurrent edit
// therefore cannot be certified by stale hardware evidence.
func (store *Store) FinalizeReaderProvision(lineID string, expectedRevision uint64, receipt OperationReceipt) (Line, OperationReceipt, error) {
	if !validIdentifier(lineID) || receipt.Kind != OperationReaderProvision ||
		receipt.State != OperationSucceeded || receipt.ExpectedCatalogRevision != expectedRevision ||
		receipt.LineID != lineID || receipt.CardID == "" || receipt.OutcomeCode != "reader_provision_identity_verified" {
		return Line{}, OperationReceipt{}, errors.New("invalid reader provision finalization")
	}
	if err := receipt.Validate(); err != nil {
		return Line{}, OperationReceipt{}, err
	}
	var line Line
	var revision uint64
	err := store.db.Update(func(transaction *bolt.Tx) error {
		metadata := transaction.Bucket(metadataBucket)
		revision = bytesUint64(metadata.Get(revisionKey))
		if revision != expectedRevision {
			return ErrRevision
		}
		operations := transaction.Bucket(operationBucket)
		if operations.Get([]byte(receipt.OperationID)) != nil {
			return ErrOperationExists
		}
		active, err := activeProvisionOperation(operations, lineID, "")
		if err != nil {
			return err
		}
		if active {
			return ErrLineOperationActive
		}
		lines := transaction.Bucket(linesBucket)
		payload := lines.Get([]byte(lineID))
		if payload == nil {
			return ErrNotFound
		}
		if err := json.Unmarshal(payload, &line); err != nil || line.normalizeAndValidate() != nil {
			return errors.New("stored line is corrupt")
		}
		if line.Enabled || line.HardwareProvisionState != "draft" || line.CardID != receipt.CardID || line.SIM.SMSC == "" {
			return ErrOperationStateChanged
		}
		ready := cloneLine(line)
		ready.Enabled = true
		ready.HardwareProvisionState = "provisioned"
		if ready.normalizeAndValidate() != nil {
			return ErrOperationStateChanged
		}
		line.HardwareProvisionState = "provisioned"
		payload, err = json.Marshal(line)
		if err != nil {
			return err
		}
		if err := lines.Put([]byte(lineID), payload); err != nil {
			return err
		}
		revision++
		receipt.CommittedCatalogRevision = revision
		operationPayload, err := json.Marshal(receipt)
		if err != nil {
			return err
		}
		if err := operations.Put([]byte(receipt.OperationID), operationPayload); err != nil {
			return err
		}
		return metadata.Put(revisionKey, uint64Bytes(revision))
	})
	if err == nil {
		store.notifyChanged()
	}
	return cloneLine(line), receipt, err
}

// BeginExistingProvisionOperation atomically disables an existing line and
// records first provision or reprovision without publishing candidate desired
// fields before hardware success is known.
func (store *Store) BeginExistingProvisionOperation(lineID string, expectedRevision uint64, receipt OperationReceipt, requestedIMEI string) (Line, OperationReceipt, error) {
	if !validIdentifier(lineID) || (receipt.Kind != OperationProvision && receipt.Kind != OperationReprovision) ||
		receipt.State != OperationPrepared || receipt.ExpectedCatalogRevision != expectedRevision ||
		receipt.LineID != lineID || !receipt.ExistingLine {
		return Line{}, OperationReceipt{}, errors.New("operation does not match existing line provision")
	}
	if err := receipt.Validate(); err != nil {
		return Line{}, OperationReceipt{}, err
	}
	var line Line
	var revision uint64
	err := store.db.Update(func(transaction *bolt.Tx) error {
		metadata := transaction.Bucket(metadataBucket)
		revision = bytesUint64(metadata.Get(revisionKey))
		if revision != expectedRevision {
			return ErrRevision
		}
		// A different, not-yet-configured card must first be claimed so its
		// saved presentation identity is included in the provision command.
		if transaction.Bucket(pendingIMEIBindingsBucket).Get([]byte(receipt.CardID)) != nil {
			return ErrIMEIBinding
		}
		operations := transaction.Bucket(operationBucket)
		if operations.Get([]byte(receipt.OperationID)) != nil {
			return ErrOperationExists
		}
		active, err := activeProvisionOperation(operations, lineID, "")
		if err != nil {
			return err
		}
		if active {
			return ErrLineOperationActive
		}
		lines := transaction.Bucket(linesBucket)
		payload := lines.Get([]byte(lineID))
		if payload == nil {
			return ErrNotFound
		}
		if err := json.Unmarshal(payload, &line); err != nil || line.normalizeAndValidate() != nil {
			return errors.New("stored line is corrupt")
		}
		if err := checkProvisionIMEI(transaction, line, receipt.CardID, requestedIMEI); err != nil {
			return err
		}
		line.Enabled = false
		payload, err = json.Marshal(line)
		if err != nil {
			return err
		}
		if err := lines.Put([]byte(lineID), payload); err != nil {
			return err
		}
		revision++
		receipt.State = OperationCatalogCommitted
		receipt.CommittedCatalogRevision = revision
		receipt.UpdatedAt = receipt.CreatedAt
		operationPayload, err := json.Marshal(receipt)
		if err != nil {
			return err
		}
		if err := operations.Put([]byte(receipt.OperationID), operationPayload); err != nil {
			return err
		}
		return metadata.Put(revisionKey, uint64Bytes(revision))
	})
	if err == nil {
		store.notifyChanged()
	}
	return cloneLine(line), receipt, err
}

// FinalizeExistingProvision atomically publishes candidate desired state and
// the intended enabled state only after the Agent reports applied.
func (store *Store) FinalizeExistingProvision(input Line, operationID, requestDigest string, now time.Time) (Line, OperationReceipt, error) {
	line := cloneLine(input)
	if err := line.normalizeAndValidate(); err != nil || !validOperationID(operationID) ||
		!sha256Digest(requestDigest) || now.IsZero() {
		return Line{}, OperationReceipt{}, errors.New("invalid existing provision finalization")
	}
	var receipt OperationReceipt
	err := store.db.Update(func(transaction *bolt.Tx) error {
		lines, cards := transaction.Bucket(linesBucket), transaction.Bucket(cardsBucket)
		operations, metadata := transaction.Bucket(operationBucket), transaction.Bucket(metadataBucket)
		currentPayload, operationPayload := lines.Get([]byte(line.ID)), operations.Get([]byte(operationID))
		if currentPayload == nil || operationPayload == nil {
			return ErrNotFound
		}
		var current Line
		if err := json.Unmarshal(currentPayload, &current); err != nil || current.normalizeAndValidate() != nil {
			return errors.New("stored line is corrupt")
		}
		if err := json.Unmarshal(operationPayload, &receipt); err != nil || receipt.Validate() != nil {
			return errors.New("stored operation receipt is corrupt")
		}
		if (receipt.Kind != OperationProvision && receipt.Kind != OperationReprovision) || !receipt.ExistingLine ||
			receipt.LineID != line.ID || receipt.RequestDigest != requestDigest || receipt.State != OperationCatalogCommitted ||
			receipt.EnableAfterSuccess == nil || current.Enabled {
			return ErrOperationStateChanged
		}
		if err := checkProvisionIMEI(transaction, current, line.CardID, line.SIM.IMEI); err != nil {
			return err
		}
		line.Enabled = *receipt.EnableAfterSuccess
		if receipt.Kind == OperationProvision {
			line.HardwareProvisionState = "provisioned"
		}
		if current.CardID != line.CardID {
			if owner := cards.Get([]byte(line.CardID)); owner != nil && string(owner) != line.ID {
				return ErrCardInUse
			}
			if err := consumePendingIMEI(transaction, &line, true); err != nil {
				return err
			}
			if err := cards.Delete([]byte(current.CardID)); err != nil {
				return err
			}
			if err := restoreHostedCardOwner(lines, cards, current.CardID); err != nil {
				return err
			}
			if err := cards.Put([]byte(line.CardID), []byte(line.ID)); err != nil {
				return err
			}
		}
		linePayload, err := json.Marshal(line)
		if err != nil {
			return err
		}
		if err := lines.Put([]byte(line.ID), linePayload); err != nil {
			return err
		}
		revision := bytesUint64(metadata.Get(revisionKey)) + 1
		receipt.State = OperationSucceeded
		receipt.OutcomeCode = "provision_applied"
		receipt.CommittedCatalogRevision = revision
		receipt.UpdatedAt = now.UTC()
		operationPayload, err = json.Marshal(receipt)
		if err != nil {
			return err
		}
		if err := operations.Put([]byte(operationID), operationPayload); err != nil {
			return err
		}
		return metadata.Put(revisionKey, uint64Bytes(revision))
	})
	if err == nil {
		store.notifyChanged()
	}
	return cloneLine(line), receipt, err
}

// FailProvisionOperation records a definitive pre-write failure. Reprovision
// restores the prior line's enabled state because candidate desired fields
// were never published; a new provision remains as a disabled draft.
func (store *Store) FailProvisionOperation(operationID, requestDigest, code, detail string, now time.Time) (Line, OperationReceipt, error) {
	if !validOperationID(operationID) || !sha256Digest(requestDigest) || code == "" || now.IsZero() {
		return Line{}, OperationReceipt{}, errors.New("invalid provision failure")
	}
	var line Line
	var receipt OperationReceipt
	err := store.db.Update(func(transaction *bolt.Tx) error {
		operations, lines, metadata := transaction.Bucket(operationBucket), transaction.Bucket(linesBucket), transaction.Bucket(metadataBucket)
		payload := operations.Get([]byte(operationID))
		if payload == nil {
			return ErrOperationNotFound
		}
		if err := json.Unmarshal(payload, &receipt); err != nil || receipt.Validate() != nil {
			return errors.New("stored operation receipt is corrupt")
		}
		if receipt.RequestDigest != requestDigest || receipt.State != OperationCatalogCommitted ||
			(receipt.Kind != OperationProvision && receipt.Kind != OperationReprovision) {
			return ErrOperationStateChanged
		}
		linePayload := lines.Get([]byte(receipt.LineID))
		if linePayload == nil {
			return ErrNotFound
		}
		if err := json.Unmarshal(linePayload, &line); err != nil || line.normalizeAndValidate() != nil {
			return errors.New("stored line is corrupt")
		}
		revision := bytesUint64(metadata.Get(revisionKey))
		if receipt.ExistingLine {
			if receipt.EnableAfterSuccess == nil {
				return ErrOperationStateChanged
			}
			line.Enabled = *receipt.EnableAfterSuccess
			linePayload, err := json.Marshal(line)
			if err != nil {
				return err
			}
			if err := lines.Put([]byte(line.ID), linePayload); err != nil {
				return err
			}
			revision++
			if err := metadata.Put(revisionKey, uint64Bytes(revision)); err != nil {
				return err
			}
		}
		receipt.State = OperationFailed
		receipt.ErrorCode = code
		receipt.ErrorDetail = detail
		receipt.CommittedCatalogRevision = revision
		receipt.UpdatedAt = now.UTC()
		payload, err := json.Marshal(receipt)
		if err != nil {
			return err
		}
		return operations.Put([]byte(operationID), payload)
	})
	if err == nil {
		store.notifyChanged()
	}
	return cloneLine(line), receipt, err
}

func activeProvisionOperation(bucket *bolt.Bucket, lineID, excludeOperationID string) (bool, error) {
	cursor := bucket.Cursor()
	for key, payload := cursor.First(); key != nil; key, payload = cursor.Next() {
		if string(key) == excludeOperationID {
			continue
		}
		var receipt OperationReceipt
		if err := json.Unmarshal(payload, &receipt); err != nil || receipt.Validate() != nil {
			return false, errors.New("stored operation receipt is corrupt")
		}
		if receipt.LineID != lineID || (receipt.Kind != OperationProvision && receipt.Kind != OperationReprovision) {
			continue
		}
		switch receipt.State {
		case OperationPrepared, OperationCatalogCommitted, OperationInProgress, OperationUnknown:
			return true, nil
		}
	}
	return false, nil
}

// FinalizeProvision atomically publishes the requested line enabled state and
// the successful operation receipt. Until this transaction commits, a line
// created/replaced for a hardware operation remains disabled, so an unknown or
// failed Agent result cannot accidentally activate it.
func (store *Store) FinalizeProvision(lineID, operationID, requestDigest string, enabled bool, now time.Time) (Line, OperationReceipt, error) {
	if !validIdentifier(lineID) || !validOperationID(operationID) || !sha256Digest(requestDigest) || now.IsZero() {
		return Line{}, OperationReceipt{}, errors.New("invalid provision finalization")
	}
	var line Line
	var receipt OperationReceipt
	err := store.db.Update(func(transaction *bolt.Tx) error {
		lines, operations, metadata := transaction.Bucket(linesBucket), transaction.Bucket(operationBucket), transaction.Bucket(metadataBucket)
		linePayload := lines.Get([]byte(lineID))
		operationPayload := operations.Get([]byte(operationID))
		if linePayload == nil || operationPayload == nil {
			return ErrNotFound
		}
		if err := json.Unmarshal(linePayload, &line); err != nil || line.normalizeAndValidate() != nil {
			return errors.New("stored line is corrupt")
		}
		if err := json.Unmarshal(operationPayload, &receipt); err != nil || receipt.Validate() != nil {
			return errors.New("stored operation receipt is corrupt")
		}
		if receipt.LineID != lineID || receipt.RequestDigest != requestDigest || receipt.State != OperationCatalogCommitted {
			return ErrOperationStateChanged
		}
		line.Enabled = enabled
		if receipt.Kind == OperationProvision {
			line.HardwareProvisionState = "provisioned"
		}
		linePayload, err := json.Marshal(line)
		if err != nil {
			return err
		}
		if err := lines.Put([]byte(lineID), linePayload); err != nil {
			return err
		}
		revision := bytesUint64(metadata.Get(revisionKey)) + 1
		receipt.State = OperationSucceeded
		receipt.OutcomeCode = "provision_applied"
		receipt.CommittedCatalogRevision = revision
		receipt.UpdatedAt = now.UTC()
		receiptPayload, err := json.Marshal(receipt)
		if err != nil {
			return err
		}
		if err := operations.Put([]byte(operationID), receiptPayload); err != nil {
			return err
		}
		return metadata.Put(revisionKey, uint64Bytes(revision))
	})
	if err == nil {
		store.notifyChanged()
	}
	return cloneLine(line), receipt, err
}

func (store *Store) put(input Line, expectedRevision *uint64, managedIMEI bool) (Line, uint64, error) {
	line := cloneLine(input)
	if managedIMEI && line.IsHostOnly() {
		return Line{}, 0, ErrHostOnly
	}
	if err := line.normalizeAndValidate(); err != nil {
		return Line{}, 0, err
	}
	var revision uint64
	err := store.db.Update(func(transaction *bolt.Tx) error {
		lines, cards := transaction.Bucket(linesBucket), transaction.Bucket(cardsBucket)
		metadata := transaction.Bucket(metadataBucket)
		operations := transaction.Bucket(operationBucket)
		revision = bytesUint64(metadata.Get(revisionKey))
		if expectedRevision != nil && revision != *expectedRevision {
			return ErrRevision
		}
		if owner := cards.Get([]byte(line.CardID)); owner != nil && string(owner) != line.ID {
			if managedIMEI {
				if ownerPayload := lines.Get(owner); ownerPayload != nil {
					var existing Line
					if json.Unmarshal(ownerPayload, &existing) == nil && existing.IsHostOnly() {
						return ErrHostOnly
					}
				}
			}
			return ErrCardInUse
		}
		if previous := lines.Get([]byte(line.ID)); previous != nil {
			var old Line
			if json.Unmarshal(previous, &old) != nil {
				return errors.New("stored line is corrupt")
			}
			if managedIMEI && old.IsHostOnly() {
				return ErrHostOnly
			}
			if old.IsAgentHosted() != line.IsAgentHosted() {
				return ErrManagedOwnershipConflict
			}
			activeDeletion, deletionErr := activeDeletionOperation(transaction.Bucket(deletionOperationBucket), line.ID)
			if deletionErr != nil {
				return deletionErr
			}
			if activeDeletion {
				return ErrLineOperationActive
			}
			active, activeErr := activeProvisionOperation(operations, line.ID, "")
			if activeErr != nil {
				return activeErr
			}
			if active {
				return ErrLineOperationActive
			}
			if managedIMEI && old.SIM.IMEI != line.SIM.IMEI {
				return ErrIMEIBindingManaged
			}
			if managedIMEI && old.HardwareProvisionState != line.HardwareProvisionState {
				return ErrHardwareProvisionStateManaged
			}
			if old.CardID != line.CardID {
				if err := cards.Delete([]byte(old.CardID)); err != nil {
					return err
				}
				if err := restoreHostedCardOwner(lines, cards, old.CardID); err != nil {
					return err
				}
			}
		} else if managedIMEI && line.SIM.IMEI != "" {
			return ErrIMEIBindingManaged
		} else if deleted, err := deletedLineIdentity(transaction.Bucket(deletionOperationBucket), line.ID); err != nil {
			return err
		} else if deleted {
			return ErrAlreadyExists
		}
		if !line.IsAgentHosted() {
			if err := consumePendingIMEI(transaction, &line, false); err != nil {
				return err
			}
		}
		payload, err := json.Marshal(line)
		if err != nil {
			return err
		}
		if err := lines.Put([]byte(line.ID), payload); err != nil {
			return err
		}
		if err := cards.Put([]byte(line.CardID), []byte(line.ID)); err != nil {
			return err
		}
		revision++
		return metadata.Put(revisionKey, uint64Bytes(revision))
	})
	if err == nil {
		store.notifyChanged()
	}
	return cloneLine(line), revision, err
}

func (store *Store) Get(id string) (Line, error) {
	line, _, err := store.GetWithRevision(id)
	return line, err
}

func (store *Store) GetWithRevision(id string) (Line, uint64, error) {
	var line Line
	var revision uint64
	err := store.db.View(func(transaction *bolt.Tx) error {
		payload := transaction.Bucket(linesBucket).Get([]byte(id))
		if payload == nil {
			return ErrNotFound
		}
		if err := json.Unmarshal(payload, &line); err != nil {
			return errors.New("stored line is corrupt")
		}
		line.Deleted = transaction.Bucket(lifecycleBucket).Get([]byte(id)) != nil
		revision = bytesUint64(transaction.Bucket(metadataBucket).Get(revisionKey))
		return line.normalizeAndValidate()
	})
	return cloneLine(line), revision, err
}

// ensureCardAvailableForManaged enforces the cardsBucket invariant for new
// core_managed lines: cardsBucket[cardID] points to the core_managed line ID
// whenever one exists, so another core_managed owner returns ErrCardInUse while
// a coexisting agent_hosted line allows the new core_managed line to take over
// the card index.
func ensureCardAvailableForManaged(lines, cards *bolt.Bucket, cardID string) error {
	owner := cards.Get([]byte(cardID))
	if owner == nil {
		return nil
	}
	ownerPayload := lines.Get(owner)
	if ownerPayload == nil {
		return errors.New("stored card index is corrupt")
	}
	var existing Line
	if json.Unmarshal(ownerPayload, &existing) != nil {
		return errors.New("stored line is corrupt")
	}
	if !existing.IsAgentHosted() {
		return ErrCardInUse
	}
	return nil
}

// restoreHostedCardOwner re-points cardsBucket[cardID] to a coexisting
// hosted-<cardID> line after a core_managed line releases cardID.
func restoreHostedCardOwner(lines, cards *bolt.Bucket, cardID string) error {
	hostedID, err := hosted.CanonicalLineID(cardID)
	if err != nil || lines.Get([]byte(hostedID)) == nil {
		return nil
	}
	return cards.Put([]byte(cardID), []byte(hostedID))
}

// UpsertHostedLineFromReport atomically records or updates one durable
// agent_hosted line keyed by canonical hosted-<ICCID>. It allows bidirectional
// coexistence alongside an active non-deleted core_managed line (inheriting
// display name/MSISDN when unset and preserving cardsBucket[cardID] pointing
// to the core_managed line), rejects takeover while a core_managed line is
// soft-deleted or undergoing permanent deletion, never consumes pending IMEI
// bindings, and avoids writing or bumping catalog Revision on unchanged
// heartbeat reports.
func (store *Store) UpsertHostedLineFromReport(input HostedLineUpsert) (Line, bool, error) {
	cardID := strings.TrimSpace(input.CardID)
	lineID, err := hosted.CanonicalLineID(cardID)
	if err != nil {
		return Line{}, false, err
	}
	candidate := Line{
		SchemaVersion:    SchemaVersion,
		ID:               lineID,
		Name:             strings.TrimSpace(input.DisplayName),
		Enabled:          true,
		CardID:           cardID,
		ExecutionMode:    string(telephony.ExecutionAgentHosted),
		Management:       string(telephony.ManagementHostOnly),
		ProviderKind:     strings.TrimSpace(input.ProviderKind),
		HostAgentID:      strings.TrimSpace(input.HostAgentID),
		OwnerPrincipalID: strings.TrimSpace(input.OwnerPrincipalID),
		SIM:              SIMConfig{MSISDN: strings.TrimSpace(input.MSISDN)},
	}
	if err := candidate.normalizeAndValidate(); err != nil {
		return Line{}, false, err
	}

	var result Line
	changed := false
	err = store.db.Update(func(transaction *bolt.Tx) error {
		lines, cards := transaction.Bucket(linesBucket), transaction.Bucket(cardsBucket)
		metadata := transaction.Bucket(metadataBucket)

		managedOwnerExists := false
		if owner := cards.Get([]byte(cardID)); owner != nil {
			ownerID := string(owner)
			ownerPayload := lines.Get(owner)
			if ownerPayload == nil {
				return errors.New("stored card index is corrupt")
			}
			var existing Line
			if json.Unmarshal(ownerPayload, &existing) != nil {
				return errors.New("stored line is corrupt")
			}
			if !existing.IsAgentHosted() {
				if transaction.Bucket(lifecycleBucket).Get(owner) != nil {
					return ErrManagedOwnershipConflict
				}
				deleting, err := activeDeletionOperation(transaction.Bucket(deletionOperationBucket), ownerID)
				if err != nil {
					return err
				}
				if deleting {
					return ErrManagedOwnershipConflict
				}
				managedOwnerExists = true
				if (candidate.Name == "" || strings.EqualFold(candidate.Name, "Local VoWiFi")) && existing.Name != "" {
					candidate.Name = existing.Name
				}
				if candidate.SIM.MSISDN == "" && existing.SIM.MSISDN != "" {
					candidate.SIM.MSISDN = existing.SIM.MSISDN
				}
			} else if ownerID != lineID {
				return ErrCardInUse
			}
		}

		if existingPayload := lines.Get([]byte(lineID)); existingPayload != nil {
			var existing Line
			if json.Unmarshal(existingPayload, &existing) != nil || existing.normalizeAndValidate() != nil {
				return errors.New("stored line is corrupt")
			}
			if !existing.IsAgentHosted() {
				return ErrManagedOwnershipConflict
			}
			// Preserve existing user-chosen display name and owner/MSISDN when report omits them.
			if existing.Name != "" {
				candidate.Name = existing.Name
			}
			if candidate.OwnerPrincipalID == "" {
				candidate.OwnerPrincipalID = existing.OwnerPrincipalID
			}
			if candidate.SIM.MSISDN == "" {
				candidate.SIM.MSISDN = existing.SIM.MSISDN
			}
			if existing.Name == candidate.Name &&
				existing.Enabled == candidate.Enabled &&
				existing.CardID == candidate.CardID &&
				existing.ExecutionMode == candidate.ExecutionMode &&
				existing.Management == candidate.Management &&
				existing.ProviderKind == candidate.ProviderKind &&
				existing.HostAgentID == candidate.HostAgentID &&
				existing.OwnerPrincipalID == candidate.OwnerPrincipalID &&
				existing.SIM.MSISDN == candidate.SIM.MSISDN &&
				transaction.Bucket(lifecycleBucket).Get([]byte(lineID)) == nil {
				result = existing
				return nil
			}
		} else if deleted, err := deletedLineIdentity(transaction.Bucket(deletionOperationBucket), lineID); err != nil {
			return err
		} else if deleted {
			return ErrAlreadyExists
		}

		if err := candidate.normalizeAndValidate(); err != nil {
			return err
		}
		payload, err := json.Marshal(candidate)
		if err != nil {
			return err
		}
		if err := lines.Put([]byte(lineID), payload); err != nil {
			return err
		}
		if !managedOwnerExists {
			if err := cards.Put([]byte(cardID), []byte(lineID)); err != nil {
				return err
			}
		}
		if err := transaction.Bucket(lifecycleBucket).Delete([]byte(lineID)); err != nil {
			return err
		}
		revision := bytesUint64(metadata.Get(revisionKey)) + 1
		if err := metadata.Put(revisionKey, uint64Bytes(revision)); err != nil {
			return err
		}
		result = candidate
		changed = true
		return nil
	})
	if err == nil && changed {
		store.notifyChanged()
	}
	return cloneLine(result), changed, err
}

// FindByCardID resolves the catalog line owning cardID (including soft-deleted
// lines), returning found=false when no line owns the card.
func (store *Store) FindByCardID(cardID string) (Line, bool, error) {
	cardID = strings.TrimSpace(cardID)
	if cardID == "" {
		return Line{}, false, nil
	}
	var line Line
	found := false
	err := store.db.View(func(transaction *bolt.Tx) error {
		owner := transaction.Bucket(cardsBucket).Get([]byte(cardID))
		if owner == nil {
			return nil
		}
		payload := transaction.Bucket(linesBucket).Get(owner)
		if payload == nil {
			return errors.New("stored card index is corrupt")
		}
		if err := json.Unmarshal(payload, &line); err != nil {
			return errors.New("stored line is corrupt")
		}
		if err := line.normalizeAndValidate(); err != nil {
			return errors.New("stored line is invalid")
		}
		line.Deleted = transaction.Bucket(lifecycleBucket).Get(owner) != nil
		found = true
		return nil
	})
	return cloneLine(line), found, err
}

func (store *Store) Snapshot() (Snapshot, error) {
	return store.snapshot(false, false)
}

// ManagedSnapshot returns only active core_managed lines for Core provider
// rendering, snapshot IPC, providerapply preflight/drain, and runtimereconcile.
func (store *Store) ManagedSnapshot() (Snapshot, error) {
	return store.snapshot(false, true)
}

// SnapshotIncludingDeleted returns active and soft-deleted lines for the
// explicit recycle-bin view. Lifecycle metadata is separate from the line
// schema so imported v1 records remain compatible.
func (store *Store) SnapshotIncludingDeleted() (Snapshot, error) {
	return store.snapshot(true, false)
}

func (store *Store) snapshot(includeDeleted, managedOnly bool) (Snapshot, error) {
	result := Snapshot{SchemaVersion: SchemaVersion, Lines: []Line{}}
	err := store.db.View(func(transaction *bolt.Tx) error {
		result.Revision = bytesUint64(transaction.Bucket(metadataBucket).Get(revisionKey))
		defaults, err := readProviderDefaults(transaction)
		if err != nil {
			return err
		}
		result.Defaults = defaults
		return transaction.Bucket(linesBucket).ForEach(func(_, payload []byte) error {
			var line Line
			if err := json.Unmarshal(payload, &line); err != nil {
				return errors.New("stored line is corrupt")
			}
			if err := line.normalizeAndValidate(); err != nil {
				return errors.New("stored line is invalid")
			}
			if managedOnly && line.IsAgentHosted() {
				return nil
			}
			deleted := transaction.Bucket(lifecycleBucket).Get([]byte(line.ID)) != nil
			if deleted && !includeDeleted {
				return nil
			}
			line.Deleted = deleted
			result.Lines = append(result.Lines, cloneLine(line))
			return nil
		})
	})
	sort.Slice(result.Lines, func(left, right int) bool { return result.Lines[left].ID < result.Lines[right].ID })
	return result, err
}

var ErrLineActive = errors.New("line must be disabled and stopped before soft-delete")

// SetDeletedExpected changes only lifecycle metadata. Soft-delete is
// deliberately fail-closed: the line must already be disabled and have no
// durable runtime intent. The line record, card index, and history remain.
func (store *Store) SetDeletedExpected(id string, deleted bool, expectedRevision uint64) (Line, uint64, error) {
	var line Line
	var revision uint64
	changed := false
	err := store.db.Update(func(transaction *bolt.Tx) error {
		payload := transaction.Bucket(linesBucket).Get([]byte(id))
		if payload == nil {
			return ErrNotFound
		}
		if err := json.Unmarshal(payload, &line); err != nil || line.normalizeAndValidate() != nil {
			return errors.New("stored line is corrupt")
		}
		if line.IsHostOnly() {
			return ErrHostOnly
		}
		metadata := transaction.Bucket(metadataBucket)
		revision = bytesUint64(metadata.Get(revisionKey))
		if revision != expectedRevision {
			return ErrRevision
		}
		lifecycle := transaction.Bucket(lifecycleBucket)
		currentlyDeleted := lifecycle.Get([]byte(id)) != nil
		if currentlyDeleted == deleted {
			line.Deleted = deleted
			return nil
		}
		if !deleted {
			active, activeErr := activeDeletionOperation(transaction.Bucket(deletionOperationBucket), id)
			if activeErr != nil {
				return activeErr
			}
			if active {
				return ErrLineOperationActive
			}
			if owner := transaction.Bucket(cardsBucket).Get([]byte(line.CardID)); owner == nil || string(owner) != id {
				return ErrCardInUse
			}
			if err := lifecycle.Delete([]byte(id)); err != nil {
				return err
			}
		} else {
			if line.Enabled {
				return ErrLineActive
			}
			intent := transaction.Bucket(runtimeIntentsBucket).Get([]byte(id))
			if len(intent) == 1 && intent[0] == 1 {
				return ErrLineActive
			}
			if err := lifecycle.Put([]byte(id), []byte{1}); err != nil {
				return err
			}
		}
		revision++
		if err := metadata.Put(revisionKey, uint64Bytes(revision)); err != nil {
			return err
		}
		line.Deleted = deleted
		changed = true
		return nil
	})
	if err == nil && changed {
		store.notifyChanged()
	}
	return cloneLine(line), revision, err
}

// RuntimeIntent returns the durable operator intent for one VoWiFi runtime.
// A missing value is intentionally distinct from false: during migration the
// reconciler adopts the current Provider state once, without starting or
// stopping anything, and persists that observation as the initial intent.
func (store *Store) RuntimeIntent(id string) (enabled, found bool, revision uint64, err error) {
	err = store.db.View(func(transaction *bolt.Tx) error {
		if transaction.Bucket(linesBucket).Get([]byte(id)) == nil {
			return ErrNotFound
		}
		value := transaction.Bucket(runtimeIntentsBucket).Get([]byte(id))
		if value != nil {
			if len(value) != 1 || (value[0] != 0 && value[0] != 1) {
				return errors.New("stored runtime intent is corrupt")
			}
			found, enabled = true, value[0] == 1
		}
		revision = bytesUint64(transaction.Bucket(metadataBucket).Get(runtimeIntentRevisionKey))
		return nil
	})
	return
}

// SetRuntimeIntent changes only the VoWiFi runtime intent. It deliberately
// does not advance the line-catalog revision used by Provider configuration
// apply, because starting or stopping a runtime does not change its config.
// lineEnabled is returned so the public control path can persist a future
// intent while refusing to bypass a globally disabled line right now.
func (store *Store) SetRuntimeIntent(id string, enabled bool, expectedCard ...string) (lineEnabled, changed bool, revision uint64, err error) {
	err = store.db.Update(func(transaction *bolt.Tx) error {
		payload := transaction.Bucket(linesBucket).Get([]byte(id))
		if payload == nil {
			return ErrNotFound
		}
		var line Line
		if json.Unmarshal(payload, &line) != nil || line.normalizeAndValidate() != nil {
			return errors.New("stored line is corrupt")
		}
		if line.IsHostOnly() {
			return ErrHostOnly
		}
		lineEnabled = line.Enabled
		// Check before the no-change return too: a retry must not reset recovery
		// state for a different card that now occupies the same line.
		if len(expectedCard) > 1 || len(expectedCard) == 1 && line.CardID != expectedCard[0] {
			return ErrRuntimeCardChanged
		}
		intents := transaction.Bucket(runtimeIntentsBucket)
		current := intents.Get([]byte(id))
		desired := byte(0)
		if enabled {
			desired = 1
		}
		metadata := transaction.Bucket(metadataBucket)
		revision = bytesUint64(metadata.Get(runtimeIntentRevisionKey))
		if len(current) == 1 && current[0] == desired {
			return nil
		}
		if err := intents.Put([]byte(id), []byte{desired}); err != nil {
			return err
		}
		changed = true
		revision++
		return metadata.Put(runtimeIntentRevisionKey, uint64Bytes(revision))
	})
	if err == nil && changed {
		store.notifyChanged()
	}
	return
}

func (store *Store) ImportEmpty(inputs []Line, receipt ImportReceipt) error {
	if len(inputs) == 0 || len(receipt.SourceSHA256) != 64 || len(receipt.EgressSourceSHA256) != 64 ||
		receipt.LineCount != len(inputs) || receipt.ImportedAt.IsZero() {
		return errors.New("invalid legacy import")
	}
	lines := make([]Line, len(inputs))
	ids, cards := make(map[string]struct{}, len(inputs)), make(map[string]struct{}, len(inputs))
	for index, input := range inputs {
		lines[index] = cloneLine(input)
		if err := lines[index].normalizeAndValidate(); err != nil {
			return fmt.Errorf("line %q: %w", input.ID, err)
		}
		if _, exists := ids[lines[index].ID]; exists {
			return errors.New("legacy import contains duplicate line IDs")
		}
		if _, exists := cards[lines[index].CardID]; exists {
			return errors.New("legacy import contains duplicate card identities")
		}
		ids[lines[index].ID], cards[lines[index].CardID] = struct{}{}, struct{}{}
	}
	receiptPayload, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	err = store.db.Update(func(transaction *bolt.Tx) error {
		lineBucket, cardBucket := transaction.Bucket(linesBucket), transaction.Bucket(cardsBucket)
		key, _ := lineBucket.Cursor().First()
		pendingKey, _ := transaction.Bucket(pendingIMEIBindingsBucket).Cursor().First()
		if key != nil || pendingKey != nil || transaction.Bucket(metadataBucket).Get(importKey) != nil {
			return ErrNotEmpty
		}
		for _, line := range lines {
			payload, err := json.Marshal(line)
			if err != nil {
				return err
			}
			if err := lineBucket.Put([]byte(line.ID), payload); err != nil {
				return err
			}
			if err := cardBucket.Put([]byte(line.CardID), []byte(line.ID)); err != nil {
				return err
			}
		}
		metadata := transaction.Bucket(metadataBucket)
		if err := metadata.Put(importKey, receiptPayload); err != nil {
			return err
		}
		return incrementRevision(metadata)
	})
	if err == nil {
		store.notifyChanged()
	}
	return err
}

func incrementRevision(metadata *bolt.Bucket) error {
	revision := bytesUint64(metadata.Get(revisionKey)) + 1
	return metadata.Put(revisionKey, uint64Bytes(revision))
}

func uint64Bytes(value uint64) []byte {
	payload := make([]byte, 8)
	binary.BigEndian.PutUint64(payload, value)
	return payload
}

func bytesUint64(payload []byte) uint64 {
	if len(payload) != 8 {
		return 0
	}
	return binary.BigEndian.Uint64(payload)
}
