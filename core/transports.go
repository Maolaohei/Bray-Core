package core

import (
	"github.com/xtls/xray-core/transport/internet"
	"github.com/xtls/xray-core/transport/internet/grpc"
	"github.com/xtls/xray-core/transport/internet/raw"
	"github.com/xtls/xray-core/transport/internet/splithttp"
	"github.com/xtls/xray-core/transport/internet/websocket"
)

// Transports provides the built-in transport table shared with internet.Transports.
// Update entries before building transport configurations or starting connections.
var Transports = map[string]internet.Transport{
	"raw":       {NewConfig: func() interface{} { return new(raw.Config) }, NewDialer: internet.DialerFromFunc(raw.Dial), Listen: raw.ListenTCP},
	"websocket": {NewConfig: func() interface{} { return new(websocket.Config) }, NewDialer: internet.DialerFromFunc(websocket.Dial), Listen: websocket.ListenWS},
	"xhttp":     {NewConfig: func() interface{} { return new(splithttp.Config) }, NewDialer: splithttp.NewDialer, Listen: splithttp.ListenXH},
	"grpc":      {NewConfig: func() interface{} { return new(grpc.Config) }, NewDialer: grpc.NewDialer, Listen: grpc.Listen},
}

func init() {
	internet.Transports = Transports
}
