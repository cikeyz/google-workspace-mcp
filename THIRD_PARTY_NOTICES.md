# Third-party notices

The [MIT License](LICENSE) applies to original code in this repository. It does
not license Google Workspace services, Google trademarks, Google user data, or
the third-party libraries linked into the Go runtime.

## Direct runtime dependencies

| Dependency | Role | License or terms |
| --- | --- | --- |
| [Google API Go Client](https://github.com/googleapis/google-api-go-client) | Google Workspace REST clients | BSD-3-Clause, see `third_party/licenses/google-api-go-client-LICENSE.txt` |
| [golang.org/x/crypto](https://cs.opensource.google/go/x/crypto) | Native SSH transport in `cmd/ssh-tunnel` | BSD-3-Clause, see `third_party/licenses/crypto-LICENSE.txt` |
| [golang.org/x/net](https://cs.opensource.google/go/x/net) | WebSocket transport in `cmd/ssh-tunnel` | BSD-3-Clause, see `third_party/licenses/net-LICENSE.txt` |
| [golang.org/x/oauth2](https://cs.opensource.google/go/x/oauth2) | OAuth 2.0 client support | BSD-3-Clause, see `third_party/licenses/oauth2-LICENSE.txt` |
| [golang.org/x/sys](https://cs.opensource.google/go/x/sys) | Platform process priority and system calls | BSD-3-Clause, see `third_party/licenses/sys-LICENSE.txt` |
| [MCP Go SDK](https://github.com/modelcontextprotocol/go-sdk) | MCP server and transport implementation | Apache-2.0 for new contributions, MIT for retained MIT contributions, and CC-BY-4.0 for documentation as described by the SDK license. See `third_party/licenses/mcp-go-sdk-LICENSE.txt`. |

The Go module graph also contains transitive dependencies. Their module paths,
versions, and checksums are recorded in `go.mod` and `go.sum`. Redistributors
should preserve the applicable license and attribution notices for the full
module graph when repackaging the binary.

## Google service terms

Using this software to access Google data remains subject to Google's current
terms and policies:

- [Google APIs Terms of Service](https://developers.google.com/terms)
- [Google API Services User Data Policy](https://developers.google.com/terms/api-services-user-data-policy)
- [Google Workspace user data and developer policy](https://developers.google.com/workspace/workspace-api-user-data-developer-policy)
- [Google Workspace Terms of Service](https://developers.google.com/workspace/terms)

These policies govern the operator's OAuth project and use of Google data. The
MIT License does not grant permission to use Google's marks or services outside
those terms.

## MCP protocol and SDK

The Model Context Protocol project is undergoing a licensing transition. The
SDK repository states that new code and specification contributions are under
Apache-2.0, retained contributions can remain MIT, and documentation outside
specifications is CC-BY-4.0. This repository uses the Go SDK as a dependency and
does not relicense the MCP specification or the SDK.

## Release archives

Release archives include this notice file and the direct dependency license
texts under `third_party/licenses`. The repository's MIT license remains the
license for the original source files only.
