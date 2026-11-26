import Foundation

struct ClientError: LocalizedError {
    let message: String
    var errorDescription: String? { message }
}

/// Talks HTTP/1.0 to voxl-tsnet over its private Unix socket. Everything here blocks; call it off the main thread.
enum Client {
    static let socketPath = NSHomeDirectory() + "/Library/Application Support/voxl-control/control.sock"

    private static func open(timeout: Int) throws -> Int32 {
        let fd = socket(AF_UNIX, SOCK_STREAM, 0)
        guard fd >= 0 else { throw ClientError(message: "No socket available") }
        var on: Int32 = 1
        setsockopt(fd, SOL_SOCKET, SO_NOSIGPIPE, &on, socklen_t(MemoryLayout<Int32>.size))
        if timeout > 0 {
            var tv = timeval(tv_sec: timeout, tv_usec: 0)
            setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, socklen_t(MemoryLayout<timeval>.size))
        }
        var addr = sockaddr_un()
        addr.sun_family = sa_family_t(AF_UNIX)
        let path = Array(socketPath.utf8)
        let room = MemoryLayout.size(ofValue: addr.sun_path) - 1
        guard path.count <= room else { close(fd); throw ClientError(message: "The socket path is too long") }
        withUnsafeMutableBytes(of: &addr.sun_path) { $0.copyBytes(from: path) }
        let rc = withUnsafePointer(to: &addr) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { connect(fd, $0, socklen_t(MemoryLayout<sockaddr_un>.size)) }
        }
        guard rc == 0 else {
            close(fd)
            throw ClientError(message: "The voxl-tsnet service is not running")
        }
        return fd
    }

    private static func send(_ fd: Int32, _ method: String, _ path: String, _ body: Data) throws {
        var d = Data("\(method) \(path) HTTP/1.0\r\nHost: voxl-control\r\nContent-Type: application/json\r\nContent-Length: \(body.count)\r\n\r\n".utf8)
        d.append(body)
        var off = 0
        while off < d.count {
            let n = d.withUnsafeBytes { write(fd, $0.baseAddress! + off, d.count - off) }
            if n <= 0 { throw ClientError(message: "The voxl-tsnet service closed the connection") }
            off += n
        }
    }

    private static func readChunk(_ fd: Int32) -> Data? {
        var buf = [UInt8](repeating: 0, count: 16384)
        let n = read(fd, &buf, buf.count)
        return n > 0 ? Data(buf[0..<n]) : nil
    }

    static func request(_ method: String, _ path: String, body: Data = Data()) throws -> Data {
        let fd = try open(timeout: 40)
        defer { close(fd) }
        try send(fd, method, path, body)
        var all = Data()
        while let c = readChunk(fd) { all.append(c) }
        guard let cut = all.range(of: Data("\r\n\r\n".utf8)),
              let head = String(data: all[..<cut.lowerBound], encoding: .utf8),
              let code = head.split(separator: " ").dropFirst().first.flatMap({ Int($0) })
        else { throw ClientError(message: "No answer from the voxl-tsnet service") }
        let payload = Data(all[cut.upperBound...])
        if code != 200 {
            let msg = (try? JSONDecoder().decode([String: String].self, from: payload))?["error"]
            throw ClientError(message: msg ?? "The voxl-tsnet service answered \(code)")
        }
        return payload
    }

    /// Reads state lines until the connection ends.
    static func events(_ onLine: (Data) -> Void) throws {
        let fd = try open(timeout: 0)
        defer { close(fd) }
        try send(fd, "GET", "/events", Data())
        var buf = Data()
        var inBody = false
        while let c = readChunk(fd) {
            buf.append(c)
            if !inBody {
                guard let cut = buf.range(of: Data("\r\n\r\n".utf8)) else { continue }
                buf = Data(buf[cut.upperBound...])
                inBody = true
            }
            while let nl = buf.firstIndex(of: 0x0A) {
                onLine(Data(buf[buf.startIndex..<nl]))
                buf = Data(buf[(nl + 1)...])
            }
        }
    }
}
