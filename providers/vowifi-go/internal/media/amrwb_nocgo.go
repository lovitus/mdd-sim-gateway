// SPDX-License-Identifier: AGPL-3.0-only

//go:build !cgo || (!linux && !windows && !android)

package media

import "errors"

const amrWBSupported = false

var errAMRWBUnavailable = errors.New("AMR-WB codec unavailable on this platform/cgo configuration")

func openAMRWBCodec(AMRWBConfig) (frameCodec, error) {
	return nil, errAMRWBUnavailable
}
