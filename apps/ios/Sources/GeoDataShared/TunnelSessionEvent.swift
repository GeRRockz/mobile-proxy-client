import Foundation

public struct TunnelSessionEvent: Codable, Equatable, Identifiable, Sendable {
    public enum Kind: String, Codable, Sendable {
        case started, stopped, networkChanged, networkLost, recovered
    }

    public enum Link: String, Codable, Sendable {
        case wifi, cellular, ethernet, other, offline
    }

    public static let limit = 10
    public static let fileName = "kagi-session-events.json"
    public let id: UUID
    public let time: Date
    public let kind: Kind
    public let from: Link?
    public let to: Link?
    public let seconds: Int?

    public init(_ kind: Kind, from: Link? = nil, to: Link? = nil, seconds: Int? = nil) {
        id = UUID()
        time = Date()
        self.kind = kind
        self.from = from
        self.to = to
        self.seconds = seconds
    }
}
