# Third-party licenses and notices

Kagi's original source code is licensed under the GNU General Public License, version 3 (GPL-3.0-only); see [LICENSE](LICENSE). Third-party software, including vendored sources, retains its original copyright and license terms. No third-party code is relicensed solely by this notice. The original license and notice documents preserved below control if this summary differs from them.

## Shared Go core

The following inventory covers the dependency versions declared in `core/go.mod` (including indirect requirements), with the local replacements shown explicitly. Copies were taken from the corresponding local dependency source packages. References identify the upstream projects or versioned module documentation.

| Module / upstream | Version | License summary | Original license and notices |
| --- | --- | --- | --- |
| [github.com/amnezia-vpn/amneziawg-go/v3](https://pkg.go.dev/github.com/amnezia-vpn/amneziawg-go/v3@v3.1.20261116) | v3.1.20261116 | MIT | [LICENSE](LICENSES/go/github.com/amnezia-vpn/amneziawg-go/v3/LICENSE) |
| [github.com/enfein/mieru/v3](https://pkg.go.dev/github.com/enfein/mieru/v3@v3.40.0) | v3.40.0 | GPL-3.0 | [LICENSE](LICENSES/go/github.com/enfein/mieru/v3/LICENSE) |
| [github.com/p1neappleXpress/OpenFlux](https://github.com/OpenFluxTeam/OpenFlux/tree/v0.18.0) | v0.18.0 | GPL-3.0-or-later | [LICENSE](LICENSES/go/github.com/OpenFluxTeam/OpenFlux/LICENSE), [NOTICE](LICENSES/go/github.com/OpenFluxTeam/OpenFlux/NOTICE) |
| [github.com/xtls/xray-core](https://github.com/XTLS/Xray-core) | vendored fork of 26.9.9 | MPL-2.0 | [LICENSE](LICENSES/go/xray-core-fedarisha/LICENSE) |
| [golang.org/x/net](https://pkg.go.dev/golang.org/x/net@v0.63.0) | v0.63.0 | BSD-3-Clause | [LICENSE](LICENSES/go/golang.org/x/net/LICENSE) |
| [golang.org/x/sys](https://pkg.go.dev/golang.org/x/sys@v0.50.0) | v0.50.0 | BSD-3-Clause | [LICENSE](LICENSES/go/golang.org/x/sys/LICENSE) |
| [google.golang.org/protobuf](https://pkg.go.dev/google.golang.org/protobuf@v1.36.12) | v1.36.12 | BSD-3-Clause | [LICENSE](LICENSES/go/google.golang.org/protobuf/LICENSE) |
| [github.com/andybalholm/brotli](https://pkg.go.dev/github.com/andybalholm/brotli@v1.0.6) | v1.0.6 | MIT | [LICENSE](LICENSES/go/github.com/andybalholm/brotli/LICENSE) |
| [github.com/apernet/quic-go](https://pkg.go.dev/github.com/apernet/quic-go@v0.65.1-0.20261109005002-2895f039137a) | v0.65.1-0.20261109005002-2895f039137a | MIT | [LICENSE](LICENSES/go/github.com/apernet/quic-go/LICENSE) |
| [github.com/aws/aws-sdk-go-v2](https://pkg.go.dev/github.com/aws/aws-sdk-go-v2@v1.48.1) | v1.48.1 | Apache-2.0 | [LICENSE.txt](LICENSES/go/github.com/aws/aws-sdk-go-v2/LICENSE.txt), [NOTICE.txt](LICENSES/go/github.com/aws/aws-sdk-go-v2/NOTICE.txt) |
| [github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream](https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream@v1.7.28) | v1.7.28 | Apache-2.0 | [LICENSE.txt](LICENSES/go/github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream/LICENSE.txt) |
| [github.com/aws/aws-sdk-go-v2/credentials](https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/credentials@v1.21.4) | v1.21.4 | Apache-2.0 | [LICENSE.txt](LICENSES/go/github.com/aws/aws-sdk-go-v2/credentials/LICENSE.txt) |
| [github.com/aws/aws-sdk-go-v2/internal/configsources](https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/internal/configsources@v1.5.13) | v1.5.13 | Apache-2.0 | [LICENSE.txt](LICENSES/go/github.com/aws/aws-sdk-go-v2/internal/configsources/LICENSE.txt) |
| [github.com/aws/aws-sdk-go-v2/internal/endpoints/v2](https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/internal/endpoints/v2@v2.8.13) | v2.8.13 | Apache-2.0 | [LICENSE.txt](LICENSES/go/github.com/aws/aws-sdk-go-v2/internal/endpoints/v2/LICENSE.txt) |
| [github.com/aws/aws-sdk-go-v2/internal/v4a](https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/internal/v4a@v1.5.13) | v1.5.13 | Apache-2.0 | [LICENSE.txt](LICENSES/go/github.com/aws/aws-sdk-go-v2/internal/v4a/LICENSE.txt) |
| [github.com/aws/aws-sdk-go-v2/service/internal/accept-encoding](https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/service/internal/accept-encoding@v1.13.26) | v1.13.26 | Apache-2.0 | [LICENSE.txt](LICENSES/go/github.com/aws/aws-sdk-go-v2/service/internal/accept-encoding/LICENSE.txt) |
| [github.com/aws/aws-sdk-go-v2/service/internal/checksum](https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/service/internal/checksum@v1.11.14) | v1.11.14 | Apache-2.0 | [LICENSE.txt](LICENSES/go/github.com/aws/aws-sdk-go-v2/service/internal/checksum/LICENSE.txt) |
| [github.com/aws/aws-sdk-go-v2/service/internal/presigned-url](https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/service/internal/presigned-url@v1.14.13) | v1.14.13 | Apache-2.0 | [LICENSE.txt](LICENSES/go/github.com/aws/aws-sdk-go-v2/service/internal/presigned-url/LICENSE.txt) |
| [github.com/aws/aws-sdk-go-v2/service/internal/s3shared](https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/service/internal/s3shared@v1.20.13) | v1.20.13 | Apache-2.0 | [LICENSE.txt](LICENSES/go/github.com/aws/aws-sdk-go-v2/service/internal/s3shared/LICENSE.txt) |
| [github.com/aws/aws-sdk-go-v2/service/s3](https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/service/s3@v1.116.1) | v1.116.1 | Apache-2.0 | [LICENSE.txt](LICENSES/go/github.com/aws/aws-sdk-go-v2/service/s3/LICENSE.txt) |
| [github.com/aws/smithy-go](https://pkg.go.dev/github.com/aws/smithy-go@v1.28.10) | v1.28.10 | Apache-2.0 | [LICENSE](LICENSES/go/github.com/aws/smithy-go/LICENSE), [NOTICE](LICENSES/go/github.com/aws/smithy-go/NOTICE) |
| [github.com/cloudflare/circl](https://pkg.go.dev/github.com/cloudflare/circl@v1.6.5) | v1.6.5 | BSD-3-Clause | [LICENSE](LICENSES/go/github.com/cloudflare/circl/LICENSE) |
| [github.com/dlclark/regexp2/v2](https://pkg.go.dev/github.com/dlclark/regexp2/v2@v2.5.2) | v2.5.2 | MIT | [LICENSE](LICENSES/go/github.com/dlclark/regexp2/v2/LICENSE) |
| [github.com/dop251/goja](https://pkg.go.dev/github.com/dop251/goja@v0.0.0-20260926152631-39ec2650adc9) | v0.0.0-20260926152631-39ec2650adc9 | MIT | [LICENSE](LICENSES/go/github.com/dop251/goja/LICENSE) |
| [github.com/dop251/goja_nodejs](https://pkg.go.dev/github.com/dop251/goja_nodejs@v0.0.0-20260918173711-b481721df8a2) | v0.0.0-20260918173711-b481721df8a2 | MIT | [LICENSE](LICENSES/go/github.com/dop251/goja_nodejs/LICENSE) |
| [github.com/ghodss/yaml](https://pkg.go.dev/github.com/ghodss/yaml@v1.0.1-0.20220118164431-d8423dcdf344) | v1.0.1-0.20220118164431-d8423dcdf344 | MIT | [LICENSE](LICENSES/go/github.com/ghodss/yaml/LICENSE) |
| [github.com/go-sourcemap/sourcemap](https://pkg.go.dev/github.com/go-sourcemap/sourcemap@v2.1.4+incompatible) | v2.1.4+incompatible | BSD-2-Clause | [LICENSE](LICENSES/go/github.com/go-sourcemap/sourcemap/LICENSE) |
| [github.com/google/btree](https://pkg.go.dev/github.com/google/btree@v1.1.3) | v1.1.3 | Apache-2.0 | [LICENSE](LICENSES/go/github.com/google/btree/LICENSE) |
| [github.com/google/gopacket](https://pkg.go.dev/github.com/google/gopacket@v1.1.19) | v1.1.19 | BSD-3-Clause | [LICENSE](LICENSES/go/github.com/google/gopacket/LICENSE) |
| [github.com/google/pprof](https://pkg.go.dev/github.com/google/pprof@v0.0.0-20240727154555-813a5fbdbec8) | v0.0.0-20240727154555-813a5fbdbec8 | Apache-2.0 | [LICENSE](LICENSES/go/github.com/google/pprof/LICENSE) |
| [github.com/google/uuid](https://pkg.go.dev/github.com/google/uuid@v1.6.0) | v1.6.0 | BSD-3-Clause | [LICENSE](LICENSES/go/github.com/google/uuid/LICENSE) |
| [github.com/gorilla/websocket](https://pkg.go.dev/github.com/gorilla/websocket@v1.5.3) | v1.5.3 | BSD-2-Clause | [LICENSE](LICENSES/go/github.com/gorilla/websocket/LICENSE) |
| [github.com/hashicorp/yamux](https://pkg.go.dev/github.com/hashicorp/yamux@v0.1.2) | v0.1.2 | MPL-2.0 | [LICENSE](LICENSES/go/github.com/hashicorp/yamux/LICENSE) |
| [github.com/huin/goupnp](https://pkg.go.dev/github.com/huin/goupnp@v1.2.0) | v1.2.0 | BSD-2-Clause | [LICENSE](LICENSES/go/github.com/huin/goupnp/LICENSE) |
| [github.com/jackpal/go-nat-pmp](https://pkg.go.dev/github.com/jackpal/go-nat-pmp@v1.0.2) | v1.0.2 | Apache-2.0 | [LICENSE](LICENSES/go/github.com/jackpal/go-nat-pmp/LICENSE) |
| [github.com/juju/ratelimit](https://pkg.go.dev/github.com/juju/ratelimit@v1.0.2) | v1.0.2 | LGPL-3.0 with upstream linking exception | [LICENSE](LICENSES/go/github.com/juju/ratelimit/LICENSE) |
| [github.com/klauspost/compress](https://pkg.go.dev/github.com/klauspost/compress@v1.20.4) | v1.20.4 | MIT | [LICENSE](LICENSES/go/github.com/klauspost/compress/LICENSE) |
| [github.com/klauspost/cpuid/v2](https://pkg.go.dev/github.com/klauspost/cpuid/v2@v2.4.2) | v2.4.2 | MIT | [LICENSE](LICENSES/go/github.com/klauspost/cpuid/v2/LICENSE) |
| [github.com/koron/go-ssdp](https://pkg.go.dev/github.com/koron/go-ssdp@v0.0.4) | v0.0.4 | MIT | [LICENSE](LICENSES/go/github.com/koron/go-ssdp/LICENSE) |
| [github.com/kr/pretty](https://pkg.go.dev/github.com/kr/pretty@v0.3.1) | v0.3.1 | MIT | [License](LICENSES/go/github.com/kr/pretty/License) |
| [github.com/libp2p/go-nat](https://pkg.go.dev/github.com/libp2p/go-nat@v1.0.1-0.20250821073202-01afc089f138) | v1.0.1-0.20250821073202-01afc089f138 | Apache-2.0 | [LICENSE](LICENSES/go/github.com/libp2p/go-nat/LICENSE) |
| [github.com/libp2p/go-netroute](https://pkg.go.dev/github.com/libp2p/go-netroute@v0.2.1) | v0.2.1 | BSD-3-Clause | [LICENSE](LICENSES/go/github.com/libp2p/go-netroute/LICENSE) |
| [github.com/miekg/dns](https://pkg.go.dev/github.com/miekg/dns@v1.1.73) | v1.1.73 | BSD-3-Clause | [LICENSE](LICENSES/go/github.com/miekg/dns/LICENSE) |
| [github.com/pelletier/go-toml](https://pkg.go.dev/github.com/pelletier/go-toml@v1.9.5) | v1.9.5 | MIT | [LICENSE](LICENSES/go/github.com/pelletier/go-toml/LICENSE) |
| [github.com/pierrec/lz4/v4](https://pkg.go.dev/github.com/pierrec/lz4/v4@v4.1.27) | v4.1.27 | BSD-3-Clause | [LICENSE](LICENSES/go/github.com/pierrec/lz4/v4/LICENSE) |
| [github.com/pion/datachannel](https://pkg.go.dev/github.com/pion/datachannel@v1.6.3) | v1.6.3 | MIT | [LICENSE](LICENSES/go/github.com/pion/datachannel/LICENSE) |
| [github.com/pion/dtls/v3](https://pkg.go.dev/github.com/pion/dtls/v3@v3.1.9) | v3.1.9 | MIT | [LICENSE](LICENSES/go/github.com/pion/dtls/v3/LICENSE) |
| [github.com/pion/ice/v4](https://pkg.go.dev/github.com/pion/ice/v4@v4.4.4) | v4.4.4 | MIT | [LICENSE](LICENSES/go/github.com/pion/ice/v4/LICENSE) |
| [github.com/pion/interceptor](https://pkg.go.dev/github.com/pion/interceptor@v0.1.49) | v0.1.49 | MIT | [LICENSE](LICENSES/go/github.com/pion/interceptor/LICENSE) |
| [github.com/pion/logging](https://pkg.go.dev/github.com/pion/logging@v0.2.4) | v0.2.4 | MIT | [LICENSE](LICENSES/go/github.com/pion/logging/LICENSE) |
| [github.com/pion/mdns/v2](https://pkg.go.dev/github.com/pion/mdns/v2@v2.2.1) | v2.2.1 | MIT | [LICENSE](LICENSES/go/github.com/pion/mdns/v2/LICENSE) |
| [github.com/pion/randutil](https://pkg.go.dev/github.com/pion/randutil@v0.1.0) | v0.1.0 | MIT | [LICENSE](LICENSES/go/github.com/pion/randutil/LICENSE) |
| [github.com/pion/rtcp](https://pkg.go.dev/github.com/pion/rtcp@v1.2.18) | v1.2.18 | MIT | [LICENSE](LICENSES/go/github.com/pion/rtcp/LICENSE) |
| [github.com/pion/rtp](https://pkg.go.dev/github.com/pion/rtp@v1.10.5) | v1.10.5 | MIT | [LICENSE](LICENSES/go/github.com/pion/rtp/LICENSE) |
| [github.com/pion/sctp](https://github.com/pion/sctp) | v1.11.3 (vendored) | MIT | [LICENSE](LICENSES/go/pion-sctp/LICENSE) |
| [github.com/pion/sdp/v3](https://pkg.go.dev/github.com/pion/sdp/v3@v3.0.20) | v3.0.20 | MIT | [LICENSE](LICENSES/go/github.com/pion/sdp/v3/LICENSE) |
| [github.com/pion/srtp/v3](https://pkg.go.dev/github.com/pion/srtp/v3@v3.1.0) | v3.1.0 | MIT | [LICENSE](LICENSES/go/github.com/pion/srtp/v3/LICENSE) |
| [github.com/pion/stun/v3](https://pkg.go.dev/github.com/pion/stun/v3@v3.1.7) | v3.1.7 | MIT | [LICENSE](LICENSES/go/github.com/pion/stun/v3/LICENSE) |
| [github.com/pion/stun/v4](https://pkg.go.dev/github.com/pion/stun/v4@v4.0.1) | v4.0.1 | MIT | [LICENSE](LICENSES/go/github.com/pion/stun/v4/LICENSE) |
| [github.com/pion/transport/v4](https://pkg.go.dev/github.com/pion/transport/v4@v4.1.0) | v4.1.0 | MIT | [LICENSE](LICENSES/go/github.com/pion/transport/v4/LICENSE) |
| [github.com/pion/transport/v5](https://pkg.go.dev/github.com/pion/transport/v5@v5.1.1) | v5.1.1 | MIT | [LICENSE](LICENSES/go/github.com/pion/transport/v5/LICENSE) |
| [github.com/pion/turn/v5](https://pkg.go.dev/github.com/pion/turn/v5@v5.1.2) | v5.1.2 | MIT | [LICENSE](LICENSES/go/github.com/pion/turn/v5/LICENSE) |
| [github.com/pion/webrtc/v4](https://pkg.go.dev/github.com/pion/webrtc/v4@v4.2.22) | v4.2.22 | MIT | [LICENSE](LICENSES/go/github.com/pion/webrtc/v4/LICENSE) |
| [github.com/pires/go-proxyproto](https://pkg.go.dev/github.com/pires/go-proxyproto@v0.16.0) | v0.16.0 | Apache-2.0 | [LICENSE](LICENSES/go/github.com/pires/go-proxyproto/LICENSE) |
| [github.com/quic-go/qpack](https://pkg.go.dev/github.com/quic-go/qpack@v0.6.0) | v0.6.0 | MIT | [LICENSE.md](LICENSES/go/github.com/quic-go/qpack/LICENSE.md) |
| [github.com/refraction-networking/utls](https://pkg.go.dev/github.com/refraction-networking/utls@v1.8.3-0.20260301010127-aa6edf4b11af) | v1.8.3-0.20260301010127-aa6edf4b11af | BSD-3-Clause | [LICENSE](LICENSES/go/github.com/refraction-networking/utls/LICENSE) |
| [github.com/robfig/cron/v3](https://pkg.go.dev/github.com/robfig/cron/v3@v3.0.1) | v3.0.1 | MIT | [LICENSE](LICENSES/go/github.com/robfig/cron/v3/LICENSE) |
| [github.com/sagernet/sing](https://pkg.go.dev/github.com/sagernet/sing@v0.5.1) | v0.5.1 | GPL-3.0-or-later | [LICENSE](LICENSES/go/github.com/sagernet/sing/LICENSE) |
| [github.com/sagernet/sing-shadowsocks](https://pkg.go.dev/github.com/sagernet/sing-shadowsocks@v0.2.7) | v0.2.7 | GPL-3.0-or-later | [LICENSE](LICENSES/go/github.com/sagernet/sing-shadowsocks/LICENSE) |
| [github.com/skip2/go-qrcode](https://pkg.go.dev/github.com/skip2/go-qrcode@v0.0.0-20200617195104-da1b6568686e) | v0.0.0-20200617195104-da1b6568686e | MIT | [LICENSE](LICENSES/go/github.com/skip2/go-qrcode/LICENSE) |
| [github.com/vishvananda/netlink](https://pkg.go.dev/github.com/vishvananda/netlink@v1.3.1) | v1.3.1 | Apache-2.0 | [LICENSE](LICENSES/go/github.com/vishvananda/netlink/LICENSE) |
| [github.com/vishvananda/netns](https://pkg.go.dev/github.com/vishvananda/netns@v0.0.5) | v0.0.5 | Apache-2.0 | [LICENSE](LICENSES/go/github.com/vishvananda/netns/LICENSE) |
| [github.com/wlynxg/anet](https://pkg.go.dev/github.com/wlynxg/anet@v0.0.5) | v0.0.5 | BSD-3-Clause | [LICENSE](LICENSES/go/github.com/wlynxg/anet/LICENSE) |
| [github.com/xjasonlyu/windivert-go](https://pkg.go.dev/github.com/xjasonlyu/windivert-go@v0.0.0-20201010013527-4239d0afa76f) | v0.0.0-20201010013527-4239d0afa76f | MIT | [LICENSE](LICENSES/go/github.com/xjasonlyu/windivert-go/LICENSE) |
| [github.com/xtls/reality](https://pkg.go.dev/github.com/xtls/reality@v0.0.0-20260908062103-8cdf7bf9c7f0) | v0.0.0-20260908062103-8cdf7bf9c7f0 | MPL-2.0, BSD-3-Clause | [LICENSE](LICENSES/go/github.com/xtls/reality/LICENSE), [LICENSE-Go](LICENSES/go/github.com/xtls/reality/LICENSE-Go) |
| [go4.org/netipx](https://pkg.go.dev/go4.org/netipx@v0.0.0-20231129151722-fdeea329fbba) | v0.0.0-20231129151722-fdeea329fbba | BSD-3-Clause | [LICENSE](LICENSES/go/go4.org/netipx/LICENSE) |
| [golang.org/x/crypto](https://pkg.go.dev/golang.org/x/crypto@v0.59.0) | v0.59.0 | BSD-3-Clause | [LICENSE](LICENSES/go/golang.org/x/crypto/LICENSE) |
| [golang.org/x/exp](https://pkg.go.dev/golang.org/x/exp@v0.0.0-20250711185948-6ae5c78190dc) | v0.0.0-20250711185948-6ae5c78190dc | BSD-3-Clause | [LICENSE](LICENSES/go/golang.org/x/exp/LICENSE) |
| [golang.org/x/sync](https://pkg.go.dev/golang.org/x/sync@v0.25.0) | v0.25.0 | BSD-3-Clause | [LICENSE](LICENSES/go/golang.org/x/sync/LICENSE) |
| [golang.org/x/text](https://pkg.go.dev/golang.org/x/text@v0.44.0) | v0.44.0 | BSD-3-Clause | [LICENSE](LICENSES/go/golang.org/x/text/LICENSE) |
| [golang.org/x/time](https://pkg.go.dev/golang.org/x/time@v0.15.0) | v0.15.0 | BSD-3-Clause | [LICENSE](LICENSES/go/golang.org/x/time/LICENSE) |
| [golang.zx2c4.com/wintun](https://pkg.go.dev/golang.zx2c4.com/wintun@v0.0.0-20230126152724-0fa3db229ce2) | v0.0.0-20230126152724-0fa3db229ce2 | MIT | [LICENSE](LICENSES/go/golang.zx2c4.com/wintun/LICENSE) |
| [golang.zx2c4.com/wireguard](https://pkg.go.dev/golang.zx2c4.com/wireguard@v0.0.0-20260522210424-ecfc5a8d5446) | v0.0.0-20260522210424-ecfc5a8d5446 | MIT | [LICENSE](LICENSES/go/golang.zx2c4.com/wireguard/LICENSE) |
| [golang.zx2c4.com/wireguard/windows](https://pkg.go.dev/golang.zx2c4.com/wireguard/windows@v1.1.1) | v1.1.1 | MIT | [COPYING](LICENSES/go/golang.zx2c4.com/wireguard/windows/COPYING) |
| [google.golang.org/genproto/googleapis/rpc](https://pkg.go.dev/google.golang.org/genproto/googleapis/rpc@v0.0.0-20260817212433-ac3dfec99bb1) | v0.0.0-20260817212433-ac3dfec99bb1 | Apache-2.0 | [LICENSE](LICENSES/go/google.golang.org/genproto/googleapis/rpc/LICENSE) |
| [google.golang.org/grpc](https://pkg.go.dev/google.golang.org/grpc@v1.85.0) | v1.85.0 | Apache-2.0 | [LICENSE](LICENSES/go/google.golang.org/grpc/LICENSE), [NOTICE.txt](LICENSES/go/google.golang.org/grpc/NOTICE.txt) |
| [gopkg.in/yaml.v2](https://pkg.go.dev/gopkg.in/yaml.v2@v2.4.0) | v2.4.0 | Apache-2.0, MIT | [LICENSE](LICENSES/go/gopkg.in/yaml.v2/LICENSE), [LICENSE.libyaml](LICENSES/go/gopkg.in/yaml.v2/LICENSE.libyaml), [NOTICE](LICENSES/go/gopkg.in/yaml.v2/NOTICE) |
| [gvisor.dev/gvisor](https://pkg.go.dev/gvisor.dev/gvisor@v0.0.0-20260530041128-23ef90c42be7) | v0.0.0-20260530041128-23ef90c42be7 | Apache-2.0 | [LICENSE](LICENSES/go/gvisor.dev/gvisor/LICENSE) |
| [lukechampine.com/blake3](https://pkg.go.dev/lukechampine.com/blake3@v1.5.3) | v1.5.3 | MIT | [LICENSE](LICENSES/go/lukechampine.com/blake3/LICENSE) |

## Android

The following dependencies are declared in the Android Gradle version catalog. Apache-2.0 metadata was checked against cached Maven POM files. The Compose BOM selects the versions of its unversioned artifacts. The Android dependency graph must be resolved again for each release to collect all transitive artifact notices (including embedded notice files).

| Dependency / upstream | Version | License | Text |
| --- | --- | --- | --- |
| [androidx.core:core-ktx](https://developer.android.com/jetpack/androidx) | 1.16.0 | Apache-2.0 | [License](LICENSES/Apache-2.0.txt) |
| [androidx.lifecycle:lifecycle-runtime-ktx](https://developer.android.com/jetpack/androidx) | 2.8.7 | Apache-2.0 | [License](LICENSES/Apache-2.0.txt) |
| [androidx.lifecycle:lifecycle-runtime-compose](https://developer.android.com/jetpack/androidx) | 2.8.7 | Apache-2.0 | [License](LICENSES/Apache-2.0.txt) |
| [androidx.activity:activity-compose](https://developer.android.com/jetpack/androidx) | 1.10.1 | Apache-2.0 | [License](LICENSES/Apache-2.0.txt) |
| [androidx.compose:compose-bom](https://developer.android.com/jetpack/androidx) | 2025.05.00 | Apache-2.0 | [License](LICENSES/Apache-2.0.txt) |
| [androidx.compose.ui:ui](https://developer.android.com/jetpack/androidx) | BOM-managed | Apache-2.0 | [License](LICENSES/Apache-2.0.txt) |
| [androidx.compose.material3:material3](https://developer.android.com/jetpack/androidx) | BOM-managed | Apache-2.0 | [License](LICENSES/Apache-2.0.txt) |
| [androidx.navigation:navigation-compose](https://developer.android.com/jetpack/androidx) | 2.8.9 | Apache-2.0 | [License](LICENSES/Apache-2.0.txt) |
| [androidx.room:room-runtime](https://developer.android.com/jetpack/androidx) | 2.7.2 | Apache-2.0 | [License](LICENSES/Apache-2.0.txt) |
| [androidx.room:room-ktx](https://developer.android.com/jetpack/androidx) | 2.7.2 | Apache-2.0 | [License](LICENSES/Apache-2.0.txt) |
| [androidx.room:room-compiler](https://developer.android.com/jetpack/androidx) | 2.7.2 | Apache-2.0 | [License](LICENSES/Apache-2.0.txt) |
| [androidx.datastore:datastore-preferences](https://developer.android.com/jetpack/androidx) | 1.1.1 | Apache-2.0 | [License](LICENSES/Apache-2.0.txt) |
| [com.squareup.okhttp3:okhttp](https://github.com/square/okhttp) | 4.12.0 | Apache-2.0 | [License](LICENSES/Apache-2.0.txt) |
| [org.jetbrains.kotlinx:kotlinx-coroutines-android](https://github.com/Kotlin/kotlinx.coroutines) | 1.8.1 | Apache-2.0 | [License](LICENSES/Apache-2.0.txt) |

## Vendored modifications and build tools

- [Xray-core](https://github.com/XTLS/Xray-core) fork: retain MPL-2.0 notices in [third_party/xray-core-fedarisha](third_party/xray-core-fedarisha). The source is included; its original file-level license remains applicable. Review fork provenance and source availability at release time.
- [Pion SCTP](https://github.com/pion/sctp): retain the MIT license in [third_party/pion-sctp](third_party/pion-sctp).
- [xtool](https://github.com/xtool-org/xtool): MIT, [original license](LICENSES/xtool/LICENSE.md). Kagi contains a patch for this independent build tool; the upstream tool itself is not part of the application by virtue of this notice.
- [Gradle](https://github.com/gradle/gradle), [Kotlin](https://github.com/JetBrains/kotlin), [KSP](https://github.com/google/ksp) and [Android Gradle Plugin](https://developer.android.com/build/releases/gradle-plugin) are build tools. Their upstream licenses and distribution requirements remain separate from the Kagi application.
- SwiftUI, NetworkExtension and Apple SDK components are system frameworks and SDKs, not Kagi-owned open-source code. Do not redistribute proprietary SDKs or tooling under this license.

## Release obligations

When distributing Kagi binaries, provide the corresponding source, applicable build scripts, and required third-party notices and license texts. Preserve upstream copyright and file-level notices, including MPL-covered files; retain the LGPL exception for juju/ratelimit and follow its actual terms. Check the complete, resolved build and embedded assets before publishing; the Android transitive inventory and historical artifacts are not certified by this document.

This document is an inventory of verified local license metadata and is not a legal opinion.
