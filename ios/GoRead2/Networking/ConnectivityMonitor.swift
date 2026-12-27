import Foundation
import Network

/// Whether the device has a network path, from `NWPathMonitor`. The screens
/// use it to disable actions that need the server while there is none, and
/// to reload once a connection returns.
///
/// A satisfied path does not prove the server is reachable, so the view
/// models also treat a request that fails with `NetworkError.noConnection`
/// as being offline until a later request succeeds.
@MainActor
final class ConnectivityMonitor: ObservableObject {
    static let shared = ConnectivityMonitor()

    @Published private(set) var isOffline = false

    private let monitor = NWPathMonitor()
    private var pendingLoss: Task<Void, Never>?
    /// How long the path must be missing before the app goes offline.
    /// Returning from the background, or moving between Wi-Fi and cellular,
    /// loses it for a moment, and the screens should not react to that.
    private static let lossDelay: Duration = .seconds(1.5)

    private init() {
        monitor.pathUpdateHandler = { [weak self] path in
            let isOffline = path.status != .satisfied
            Task { @MainActor [weak self] in
                self?.pathChanged(isOffline: isOffline)
            }
        }
        monitor.start(queue: DispatchQueue(label: "org.jeffreypratt.goread2.connectivity", qos: .utility))
    }

    private func pathChanged(isOffline: Bool) {
        pendingLoss?.cancel()
        pendingLoss = nil
        guard isOffline != self.isOffline else { return }
        guard isOffline else {
            self.isOffline = false
            return
        }
        pendingLoss = Task {
            guard (try? await Task.sleep(for: Self.lossDelay)) != nil else { return }
            self.isOffline = true
        }
    }
}
