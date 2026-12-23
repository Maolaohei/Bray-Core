package http2

// Firefox HTTP/2 connection behavior used by the optional Firefox profile.
// These are protocol defaults from Gecko's Http2Session and Http2StreamBase at
// mozilla-firefox/firefox commit a7e2219c438f305ad65f3a031d2b8b63f5e55a9c.
// This approximates an ordinary request, not every Firefox request class or a
// TLS fingerprint. In particular the Go HPACK encoder is retained and Go's
// http.Header map cannot recover Firefox's original insertion order; the
// Firefox header order is a deterministic approximation.
const (
	firefoxHeaderTableSize  = 64 << 10
	firefoxAdvertisedStream = 128 << 10
	firefoxConnWindow       = 12 << 20

	// Http2StreamBase::SetPriority maps PRIORITY_NORMAL (0) to wire weight 21
	// with dependency 0 and no exclusive bit. Navigation/Leader requests use a
	// different weight; this client's requests are ordinary requests.
	firefoxNormalPriorityWeight = 21
)

// setFirefoxDefaults applies Firefox's receive defaults only where the caller
// did not request an explicit value. MaxUploadBufferPerStream is the effective
// receive window (12 MiB by default); the initial SETTINGS frame advertises
// 128 KiB and each new stream is opened up with a WINDOW_UPDATE, as Firefox does.
func (conf *http2Config) setFirefoxDefaults() {
	setDefault(&conf.MaxDecoderHeaderTableSize, 1, conf.MaxDecoderHeaderTableSize, firefoxHeaderTableSize)
	setDefault(&conf.MaxEncoderHeaderTableSize, 1, conf.MaxEncoderHeaderTableSize, firefoxHeaderTableSize)
	setDefault(&conf.MaxReadFrameSize, 1, conf.MaxReadFrameSize, minMaxFrameSize)
	setDefault(&conf.MaxUploadBufferPerStream, 1, conf.MaxUploadBufferPerStream, firefoxConnWindow)
	if conf.MaxUploadBufferPerConnection < initialWindowSize {
		conf.MaxUploadBufferPerConnection = firefoxConnWindow
	}
}

// firefoxAdvertisedStreamWindow returns the stream window put in SETTINGS.
// An explicit h2Params stream window below 128 KiB is respected; a larger
// effective window uses Firefox's 128 KiB advertisement plus a stream update.
func firefoxAdvertisedStreamWindow(effective int32) uint32 {
	return uint32(min(effective, int32(firefoxAdvertisedStream)))
}

func firefoxStreamWindowUpdate(effective int32) uint32 {
	advertised := firefoxAdvertisedStreamWindow(effective)
	if uint32(effective) <= advertised {
		return 0
	}
	return uint32(effective) - advertised
}

// firefoxSettings is the ordered initial SETTINGS payload observed for Firefox:
// HEADER_TABLE_SIZE, ENABLE_PUSH=0, INITIAL_WINDOW_SIZE=128 KiB,
// MAX_FRAME_SIZE=16 KiB. Firefox does not advertise MAX_HEADER_LIST_SIZE.
func firefoxSettings(conf *http2Config) []Setting {
	return []Setting{
		{ID: SettingHeaderTableSize, Val: conf.MaxDecoderHeaderTableSize},
		{ID: SettingEnablePush, Val: 0},
		{ID: SettingInitialWindowSize, Val: firefoxAdvertisedStreamWindow(conf.MaxUploadBufferPerStream)},
		{ID: SettingMaxFrameSize, Val: conf.MaxReadFrameSize},
	}
}

func firefoxPriority() PriorityParam {
	return PriorityParam{StreamDep: 0, Exclusive: false, Weight: firefoxNormalPriorityWeight}
}
