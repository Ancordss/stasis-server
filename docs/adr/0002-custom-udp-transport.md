# Custom UDP transport and native iOS media pipeline

With a Moonlight-class target of ≤ 50 ms glass-to-glass at 60 fps, WebRTC is discarded as the media transport: WebRTC is constrained by its jitter buffer, SCTP and the iOS stack, and does not guarantee that budget. The Server will use a custom UDP protocol with sequencing, fragmentation, FEC, NACK/keyframe and AEAD encryption, keeping HTTP/WSS for control and signaling, and the iOS app will build the native pipeline with Network.framework, VideoToolbox, Metal and AudioUnit.
