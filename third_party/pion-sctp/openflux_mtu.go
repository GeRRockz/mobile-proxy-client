package sctp

// SetOutboundMTU — расширение форка OpenFlux (их third_party/sctp,
// OPENFLUX_PATCH.md: «the MTU of a data channel's packets can be set» —
// оригинальный патч даёт переопределить MTU ассоциации после создания,
// потому что pion/webrtc всегда просит 1191). В этой сборке форка
// pion/sctp v1.11.3 применяется no-op: путь script/WebRTC-транспортов
// (единственный потребитель) в нашем ядре не используется, реальный
// override MTU не нужен.
func SetOutboundMTU(mtu uint32) error {
	_ = mtu
	return nil
}
