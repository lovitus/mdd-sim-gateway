// SPDX-License-Identifier: AGPL-3.0-only

//go:build !cgo

package media

import "errors"

const amrNBSupported = false

var ErrCodecUnavailable = errors.New("native audio codec library is unavailable without cgo")

func openAMRNBCodec(AMRNBConfig) (frameCodec, error) {
	return nil, ErrCodecUnavailable
}
