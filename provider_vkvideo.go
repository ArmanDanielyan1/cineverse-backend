package main

// vkvideo (a.k.a. "habster" / befriend.stravers.live) resolver — NOT USED.
//
// Investigated and set aside in favour of the initem provider. Findings, so the
// decision is documented rather than re-litigated:
//   - The habster page builds this source as
//       https://befriend.stravers.live/?token=<site>&kp=<kinopoiskId>
//   - That embed's stream URL is produced by a heavily obfuscated webpack bundle
//     (/build/app.*.js, obfuscator.io-style string-array VM). The API endpoint
//     and token signing are computed at runtime, so there is nothing static to
//     replay — a pure-Go resolver is not viable. This source would need the
//     headless-browser fallback.
//   - Its manifest is Origin-gated to https://befriend.stravers.live (the HLS
//     proxy can inject that via the gate* constants below if ever revived).
//
// initem serves the same catalogue with the HLS URL in plain JSON and no gate,
// so we use that instead. This type is kept only as documentation and is not in
// the providers chain.

import (
	"context"
	"errors"
)

type vkvideoProvider struct{}

func (v *vkvideoProvider) Name() string { return "vkvideo" }

func (v *vkvideoProvider) Resolve(ctx context.Context, m MediaMeta) (*Stream, error) {
	_ = gateOrigin
	_ = gateReferer
	return nil, errors.New("vkvideo source needs a headless browser (obfuscated client JS); use initem")
}

// Known gate headers for vkvideo.cloud, kept for a possible headless revival.
const (
	gateOrigin  = "https://befriend.stravers.live"
	gateReferer = "https://befriend.stravers.live/"
)
