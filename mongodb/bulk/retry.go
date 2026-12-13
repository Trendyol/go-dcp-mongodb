package bulk

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"math/big"
	"net"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/mongo"
)

const (
	errClassTimeout       = "timeout"
	errClassNetwork       = "network"
	errClassPrimaryChange = "primary_change"
	errClassDuplicateKey  = "duplicate_key"
	errClassWriteConcern  = "write_concern"
	errClassValidation    = "validation"
	errClassAuth          = "auth"
	errClassOther         = "other"

	mongoCodeHostUnreachable       = 6
	mongoCodeHostNotFound          = 7
	mongoCodeUnauthorized          = 13
	mongoCodeAuthFailed            = 18
	mongoCodeMaxTimeMSExpired      = 50
	mongoCodeShardKeyNotFound      = 61
	mongoCodeWriteConcernFailed    = 64
	mongoCodeImmutableField        = 66
	mongoCodeNetworkTimeout        = 89
	mongoCodeShutdownInProgress    = 91
	mongoCodeDocValidationFailure  = 121
	mongoCodePrimarySteppedDown    = 189
	mongoCodeSocketException       = 9001
	mongoCodeNotWritablePrimary    = 10107
	mongoCodeDuplicateKey          = 11000
	mongoCodeDuplicateKeyCapped    = 11001
	mongoCodeInterruptedShutdown   = 11600
	mongoCodeInterruptedReplChange = 11602
	mongoCodeNotPrimaryNoSecondary = 13435
	mongoCodeNotPrimaryOrSecondary = 13436
)

func isUnambiguousPreExecCode(code int) bool {
	switch code {
	case mongoCodeHostUnreachable,
		mongoCodeHostNotFound,
		mongoCodeShutdownInProgress,
		mongoCodePrimarySteppedDown,
		mongoCodeNotWritablePrimary,
		mongoCodeInterruptedShutdown,
		mongoCodeInterruptedReplChange,
		mongoCodeNotPrimaryNoSecondary,
		mongoCodeNotPrimaryOrSecondary:
		return true
	default:
		return false
	}
}

func isAmbiguousRetryableCode(code int) bool {
	switch code {
	case mongoCodeMaxTimeMSExpired,
		mongoCodeWriteConcernFailed,
		mongoCodeNetworkTimeout,
		mongoCodeSocketException:
		return true
	default:
		return false
	}
}

func isRetryableWriteError(we mongo.BulkWriteError, idempotent bool) bool {
	if we.Code == mongoCodeDuplicateKey || we.Code == mongoCodeDuplicateKeyCapped ||
		we.Code == mongoCodeDocValidationFailure || we.Code == mongoCodeImmutableField ||
		we.Code == mongoCodeShardKeyNotFound || we.Code == mongoCodeUnauthorized ||
		we.Code == mongoCodeAuthFailed {
		return false
	}
	if isUnambiguousPreExecCode(we.Code) {
		return true
	}
	return idempotent && isAmbiguousRetryableCode(we.Code)
}

func isRetryableWriteConcernError(wce *mongo.WriteConcernError, idempotent bool) bool {
	if wce == nil || !idempotent {
		return false
	}
	return isUnambiguousPreExecCode(wce.Code) || wce.Code == mongoCodeWriteConcernFailed || wce.Code == mongoCodeMaxTimeMSExpired
}

func isUnambiguousPreExecMongoError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, mongo.ErrClientDisconnected) {
		return false
	}
	var srvErr mongo.ServerError
	if errors.As(err, &srvErr) {
		if srvErr.HasErrorLabel("RetryableWriteError") {
			return true
		}
	}
	var cmdErr mongo.CommandError
	if errors.As(err, &cmdErr) {
		return isUnambiguousPreExecCode(int(cmdErr.Code))
	}
	return false
}

func isRetryableMongoError(err error, idempotent bool) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, mongo.ErrClientDisconnected) {
		return false
	}
	if mongo.IsDuplicateKeyError(err) {
		return false
	}
	if isUnambiguousPreExecMongoError(err) {
		return true
	}
	if !idempotent {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		mongo.IsTimeout(err) ||
		mongo.IsNetworkError(err) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var cmdErr mongo.CommandError
	if errors.As(err, &cmdErr) {
		return isAmbiguousRetryableCode(int(cmdErr.Code))
	}
	return false
}

func classifyMongoErrorCode(code int) string {
	switch code {
	case mongoCodeDuplicateKey, mongoCodeDuplicateKeyCapped:
		return errClassDuplicateKey
	case mongoCodeDocValidationFailure, mongoCodeImmutableField, mongoCodeShardKeyNotFound:
		return errClassValidation
	case mongoCodeUnauthorized, mongoCodeAuthFailed:
		return errClassAuth
	case mongoCodeWriteConcernFailed:
		return errClassWriteConcern
	case mongoCodeMaxTimeMSExpired, mongoCodeNetworkTimeout:
		return errClassTimeout
	case mongoCodeNotWritablePrimary,
		mongoCodePrimarySteppedDown,
		mongoCodeShutdownInProgress,
		mongoCodeInterruptedShutdown,
		mongoCodeInterruptedReplChange,
		mongoCodeNotPrimaryNoSecondary,
		mongoCodeNotPrimaryOrSecondary:
		return errClassPrimaryChange
	case mongoCodeHostUnreachable, mongoCodeHostNotFound, mongoCodeSocketException:
		return errClassNetwork
	default:
		return ""
	}
}

func classifyMongoError(err error) string {
	if err == nil {
		return ""
	}
	if mongo.IsDuplicateKeyError(err) {
		return errClassDuplicateKey
	}
	if errors.Is(err, context.DeadlineExceeded) || mongo.IsTimeout(err) {
		return errClassTimeout
	}
	if cls := classifyStructuredMongoError(err); cls != "" {
		return cls
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || mongo.IsNetworkError(err) {
		return errClassNetwork
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return errClassTimeout
		}
		return errClassNetwork
	}
	return classifyMongoErrorMessage(err.Error())
}

func classifyStructuredMongoError(err error) string {
	var bwe mongo.BulkWriteException
	if errors.As(err, &bwe) {
		if len(bwe.WriteErrors) > 0 {
			if cls := classifyMongoErrorCode(bwe.WriteErrors[0].Code); cls != "" {
				return cls
			}
		}
		if bwe.WriteConcernError != nil {
			if cls := classifyMongoErrorCode(bwe.WriteConcernError.Code); cls != "" {
				return cls
			}
			return errClassWriteConcern
		}
	}
	var cmdErr mongo.CommandError
	if errors.As(err, &cmdErr) {
		return classifyMongoErrorCode(int(cmdErr.Code))
	}
	return ""
}

func classifyMongoErrorMessage(raw string) string {
	msg := strings.ToLower(raw)
	switch {
	case strings.Contains(msg, "auth") || strings.Contains(msg, "unauthorized"):
		return errClassAuth
	case strings.Contains(msg, "validation") || strings.Contains(msg, "immutable") || strings.Contains(msg, "shard key"):
		return errClassValidation
	case strings.Contains(msg, "duplicate key") || strings.Contains(msg, "e11000"):
		return errClassDuplicateKey
	case strings.Contains(msg, "write concern"):
		return errClassWriteConcern
	default:
		return errClassOther
	}
}

func jitteredBackoff(base time.Duration) time.Duration {
	if base <= time.Millisecond {
		return base
	}
	span := base / 5
	if span <= 0 {
		return base
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(span*2)+1))
	if err != nil {
		return base
	}
	return (base - span) + time.Duration(n.Int64())
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
