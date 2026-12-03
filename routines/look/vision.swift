// look-vision читает один кадр и печатает JSON меты.
// Вход — JSON на stdin: path, reference, at, parts, samples, work.
// Пиксели наружу не пишет. В work при compare кладёт a.png и b.png для VMAF.
import Foundation
import Darwin
import CoreGraphics
import ImageIO
import Vision
import AVFoundation
import CoreMedia

let maxEdge = 1280
let barLuma: Float = 16
let motionChanged = 8

struct Request: Decodable {
    var path: String = ""
    var reference: String?
    var at: Double?
    var parts: [String]?
    var samples: Int?
    var work: String?
}

struct Fail: Error {
    var message: String
}

struct Pic {
    var image: CGImage
    var w: Int
    var h: Int
    var luma: [Float]
    var rgba: [UInt8]
    var histY = [Int](repeating: 0, count: 256)
    var histR = [Int](repeating: 0, count: 256)
    var histG = [Int](repeating: 0, count: 256)
    var histB = [Int](repeating: 0, count: 256)
    var sumR = 0.0
    var sumG = 0.0
    var sumB = 0.0
    var sumY = 0.0
    var sumY2 = 0.0
    var sumSat = 0.0
    var n = 0
    var shadow = 0
    var highlight = 0
}

func finishError(_ message: String) -> Never {
    let data = (try? JSONSerialization.data(withJSONObject: ["error": message])) ?? Data()
    FileHandle.standardOutput.write(data)
    FileHandle.standardOutput.write(Data([10]))
    exit(1)
}

func r1(_ v: Double) -> Double { (v * 10).rounded() / 10 }
func r2(_ v: Double) -> Double { (v * 100).rounded() / 100 }
func r3(_ v: Double) -> Double { (v * 1000).rounded() / 1000 }
func whole(_ v: Double) -> Int { Int(v.rounded()) }

func loadStill(_ url: URL) -> (CGImage, Int, Int)? {
    guard let src = CGImageSourceCreateWithURL(url as CFURL, nil) else { return nil }
    guard CGImageSourceGetCount(src) > 0 else { return nil }
    if let type = CGImageSourceGetType(src) as String? {
        let low = type.lowercased()
        if low.contains("movie") || low.contains("mpeg-4") || low.contains("video") {
            return nil
        }
    }
    let opts: [CFString: Any] = [
        kCGImageSourceCreateThumbnailFromImageAlways: true,
        kCGImageSourceCreateThumbnailWithTransform: true,
        kCGImageSourceThumbnailMaxPixelSize: maxEdge,
    ]
    guard let image = CGImageSourceCreateThumbnailAtIndex(src, 0, opts as CFDictionary)
        ?? CGImageSourceCreateImageAtIndex(src, 0, nil) else {
        return nil
    }
    var width = image.width
    var height = image.height
    if let props = CGImageSourceCopyPropertiesAtIndex(src, 0, nil) as? [CFString: Any] {
        let pw = (props[kCGImagePropertyPixelWidth] as? Int) ?? (props[kCGImagePropertyPixelWidth] as? NSNumber)?.intValue
        let ph = (props[kCGImagePropertyPixelHeight] as? Int) ?? (props[kCGImagePropertyPixelHeight] as? NSNumber)?.intValue
        if let pw, let ph, pw > 0, ph > 0 {
            let orient = (props[kCGImagePropertyOrientation] as? Int) ?? (props[kCGImagePropertyOrientation] as? NSNumber)?.intValue ?? 1
            if orient >= 5 && orient <= 8 {
                width = ph
                height = pw
            } else {
                width = pw
                height = ph
            }
        }
    }
    return (image, width, height)
}

final class VideoBox {
    var value: (CGImage, Int, Int, Double, Double)?
    var failure: Fail?
}

func loadVideo(_ url: URL, at: Double) throws -> (CGImage, Int, Int, Double, Double) {
    let box = VideoBox()
    let sem = DispatchSemaphore(value: 0)
    Task {
        do {
            box.value = try await loadVideoAsync(url, at: at)
        } catch let fail as Fail {
            box.failure = fail
        } catch {
            box.failure = Fail(message: "cannot read frame")
        }
        sem.signal()
    }
    sem.wait()
    if let value = box.value {
        return value
    }
    throw box.failure ?? Fail(message: "cannot read frame")
}

func loadVideoAsync(_ url: URL, at: Double) async throws -> (CGImage, Int, Int, Double, Double) {
    let asset = AVURLAsset(url: url)
    let tracks = try await asset.loadTracks(withMediaType: .video)
    guard let track = tracks.first else {
        throw Fail(message: "cannot read frame")
    }
    let natural = try await track.load(.naturalSize)
    let transform = try await track.load(.preferredTransform)
    let transformed = natural.applying(transform)
    var width = Int(abs(transformed.width).rounded())
    var height = Int(abs(transformed.height).rounded())
    let duration = CMTimeGetSeconds(try await asset.load(.duration))
    var when = at
    if duration.isFinite, duration > 0, when > duration {
        when = max(0, duration - 0.05)
    }
    let gen = AVAssetImageGenerator(asset: asset)
    gen.appliesPreferredTrackTransform = true
    gen.maximumSize = CGSize(width: maxEdge, height: maxEdge)
    gen.requestedTimeToleranceBefore = CMTime(seconds: 0.2, preferredTimescale: 600)
    gen.requestedTimeToleranceAfter = CMTime(seconds: 0.2, preferredTimescale: 600)
    let made = try await gen.image(at: CMTime(seconds: when, preferredTimescale: 600))
    let image = made.image
    if width <= 0 || height <= 0 {
        width = image.width
        height = image.height
    }
    let shown = CMTimeGetSeconds(made.actualTime)
    let used = shown.isFinite && shown >= 0 ? shown : when
    let dur = duration.isFinite && duration > 0 ? duration : 0
    return (image, width, height, used, dur)
}

func render(_ image: CGImage, width: Int, height: Int) throws -> Pic {
    let w = max(1, width)
    let h = max(1, height)
    let colorSpace = CGColorSpaceCreateDeviceRGB()
    let info = CGBitmapInfo.byteOrder32Big.rawValue | CGImageAlphaInfo.premultipliedLast.rawValue
    guard let ctx = CGContext(
        data: nil,
        width: w,
        height: h,
        bitsPerComponent: 8,
        bytesPerRow: 0,
        space: colorSpace,
        bitmapInfo: info
    ) else {
        throw Fail(message: "cannot read frame")
    }
    ctx.interpolationQuality = .high
    ctx.translateBy(x: 0, y: CGFloat(h))
    ctx.scaleBy(x: 1, y: -1)
    ctx.draw(image, in: CGRect(x: 0, y: 0, width: w, height: h))
    guard let rendered = ctx.makeImage(), let raw = ctx.data else {
        throw Fail(message: "cannot read frame")
    }
    let rowBytes = ctx.bytesPerRow
    let buf = raw.bindMemory(to: UInt8.self, capacity: rowBytes * h)
    var pic = Pic(image: rendered, w: w, h: h, luma: [Float](repeating: 0, count: w * h), rgba: [UInt8](repeating: 0, count: w * h * 4))
    for y in 0..<h {
        for x in 0..<w {
            let p = buf + (h - 1 - y) * rowBytes + x * 4
            let alpha = Int(p[3])
            var r = Int(p[0])
            var g = Int(p[1])
            var b = Int(p[2])
            if alpha == 0 {
                r = 0
                g = 0
                b = 0
            } else if alpha < 255 {
                r = min(255, r * 255 / alpha)
                g = min(255, g * 255 / alpha)
                b = min(255, b * 255 / alpha)
            }
            let yv = 0.2126 * Float(r) + 0.7152 * Float(g) + 0.0722 * Float(b)
            let i = y * w + x
            pic.luma[i] = yv
            let o = i * 4
            pic.rgba[o] = UInt8(r)
            pic.rgba[o + 1] = UInt8(g)
            pic.rgba[o + 2] = UInt8(b)
            pic.rgba[o + 3] = 255
            let yi = min(255, max(0, Int(yv.rounded())))
            pic.histY[yi] += 1
            pic.histR[r] += 1
            pic.histG[g] += 1
            pic.histB[b] += 1
            pic.sumR += Double(r)
            pic.sumG += Double(g)
            pic.sumB += Double(b)
            pic.sumY += Double(yv)
            pic.sumY2 += Double(yv) * Double(yv)
            let mx = max(r, g, b)
            let mn = min(r, g, b)
            if mx > 0 {
                pic.sumSat += Double(mx - mn) / Double(mx)
            }
            if yi < 8 {
                pic.shadow += 1
            }
            if yi > 247 {
                pic.highlight += 1
            }
            pic.n += 1
        }
    }
    return pic
}

func fitSize(_ image: CGImage) -> (Int, Int) {
    let w = max(1, image.width)
    let h = max(1, image.height)
    let long = max(w, h)
    if long <= maxEdge {
        return (w, h)
    }
    let scale = Double(maxEdge) / Double(long)
    return (max(1, Int((Double(w) * scale).rounded())), max(1, Int((Double(h) * scale).rounded())))
}

func percentile(_ hist: [Int], _ total: Int, _ p: Double) -> Int {
    if total <= 0 {
        return 0
    }
    let target = Int((Double(total - 1) * p).rounded())
    var seen = 0
    for i in 0..<hist.count {
        seen += hist[i]
        if seen > target {
            return i
        }
    }
    return 255
}

func colorJSON(_ pic: Pic) -> [String: Any] {
    let n = max(pic.n, 1)
    let meanR = pic.sumR / Double(n)
    let meanB = pic.sumB / Double(n)
    return [
        "mean_rgb": [whole(meanR), whole(pic.sumG / Double(n)), whole(meanB)],
        "luma": whole(pic.sumY / Double(n)),
        "shadow_clip": r3(Double(pic.shadow) / Double(n)),
        "highlight_clip": r3(Double(pic.highlight) / Double(n)),
        "saturation": r2(pic.sumSat / Double(n)),
        "warmth": whole(meanR - meanB),
    ]
}

func sharpness(_ pic: Pic) -> Double {
    if pic.w < 3 || pic.h < 3 {
        return 0
    }
    var sum = 0.0
    var sum2 = 0.0
    var n = 0.0
    for y in 1..<(pic.h - 1) {
        for x in 1..<(pic.w - 1) {
            let c = pic.luma[y * pic.w + x]
            let v = Double(pic.luma[y * pic.w + x - 1] + pic.luma[y * pic.w + x + 1] + pic.luma[(y - 1) * pic.w + x] + pic.luma[(y + 1) * pic.w + x] - 4 * c)
            sum += v
            sum2 += v * v
            n += 1
        }
    }
    if n == 0 {
        return 0
    }
    let mean = sum / n
    return max(0, sum2 / n - mean * mean)
}

func noise(_ pic: Pic) -> Double {
    if pic.w < 3 || pic.h < 3 {
        return 0
    }
    var acc = 0.0
    var n = 0.0
    for y in 1..<(pic.h - 1) {
        for x in 1..<(pic.w - 1) {
            var mn = Float.greatestFiniteMagnitude
            var mx = -Float.greatestFiniteMagnitude
            var sum: Float = 0
            for dy in -1...1 {
                for dx in -1...1 {
                    let v = pic.luma[(y + dy) * pic.w + (x + dx)]
                    mn = min(mn, v)
                    mx = max(mx, v)
                    sum += v
                }
            }
            if mx - mn < 12 {
                let center = pic.luma[y * pic.w + x]
                acc += Double(abs(center - sum / 9))
                n += 1
            }
        }
    }
    if n < 64 {
        return 0
    }
    return acc / n
}

func bars(_ pic: Pic, origW: Int, origH: Int) -> [String: Int] {
    func rowMean(_ y: Int) -> Float {
        var s: Float = 0
        let o = y * pic.w
        for x in 0..<pic.w {
            s += pic.luma[o + x]
        }
        return s / Float(max(pic.w, 1))
    }
    func colMean(_ x: Int) -> Float {
        var s: Float = 0
        for y in 0..<pic.h {
            s += pic.luma[y * pic.w + x]
        }
        return s / Float(max(pic.h, 1))
    }
    var top = 0
    while top < pic.h && rowMean(top) < barLuma { top += 1 }
    var bottom = 0
    while bottom < pic.h - top && rowMean(pic.h - 1 - bottom) < barLuma { bottom += 1 }
    var left = 0
    while left < pic.w && colMean(left) < barLuma { left += 1 }
    var right = 0
    while right < pic.w - left && colMean(pic.w - 1 - right) < barLuma { right += 1 }
    if top + bottom >= pic.h * 4 / 5 {
        top = 0
        bottom = 0
    }
    if left + right >= pic.w * 4 / 5 {
        left = 0
        right = 0
    }
    func scale(_ n: Int, _ analysis: Int, _ original: Int) -> Int {
        if analysis <= 0 || original <= 0 {
            return 0
        }
        return Int((Double(n) * Double(original) / Double(analysis)).rounded())
    }
    return [
        "top": scale(top, pic.h, origH),
        "bottom": scale(bottom, pic.h, origH),
        "left": scale(left, pic.w, origW),
        "right": scale(right, pic.w, origW),
    ]
}

func qualityJSON(_ pic: Pic, origW: Int, origH: Int) -> [String: Any] {
    let n = max(pic.n, 1)
    let mean = pic.sumY / Double(n)
    let contrast = max(0, pic.sumY2 / Double(n) - mean * mean)
    return [
        "sharpness": r1(sharpness(pic)),
        "noise": r1(noise(pic)),
        "contrast": r1(contrast.squareRoot()),
        "black": mean < 12,
        "percentiles": [
            "y": [percentile(pic.histY, pic.n, 0.01), percentile(pic.histY, pic.n, 0.50), percentile(pic.histY, pic.n, 0.99)],
            "r": [percentile(pic.histR, pic.n, 0.01), percentile(pic.histR, pic.n, 0.50), percentile(pic.histR, pic.n, 0.99)],
            "g": [percentile(pic.histG, pic.n, 0.01), percentile(pic.histG, pic.n, 0.50), percentile(pic.histG, pic.n, 0.99)],
            "b": [percentile(pic.histB, pic.n, 0.01), percentile(pic.histB, pic.n, 0.50), percentile(pic.histB, pic.n, 0.99)],
        ],
        "bars": bars(pic, origW: origW, origH: origH),
    ]
}

func hash8(_ pic: Pic) -> UInt64 {
    var vals = [Float]()
    vals.reserveCapacity(64)
    for y in 0..<8 {
        for x in 0..<8 {
            let sx = min(pic.w - 1, x * pic.w / 8)
            let sy = min(pic.h - 1, y * pic.h / 8)
            vals.append(pic.luma[sy * pic.w + sx])
        }
    }
    let med = vals.sorted()[32]
    var bits: UInt64 = 0
    for (i, v) in vals.enumerated() where v >= med {
        bits |= 1 << UInt64(i)
    }
    return bits
}

func hamming(_ a: UInt64, _ b: UInt64) -> Int {
    (a ^ b).nonzeroBitCount
}

func psnr(_ a: [Float], _ b: [Float]) -> Double {
    let n = min(a.count, b.count)
    if n == 0 {
        return 0
    }
    var mse = 0.0
    for i in 0..<n {
        let d = Double(a[i] - b[i])
        mse += d * d
    }
    mse /= Double(n)
    if mse < 1e-8 {
        return 100
    }
    return 10 * log10(255.0 * 255.0 / mse)
}

func ssim(_ a: [Float], _ b: [Float]) -> Double {
    let n = min(a.count, b.count)
    if n == 0 {
        return 0
    }
    var ma = 0.0
    var mb = 0.0
    for i in 0..<n {
        ma += Double(a[i])
        mb += Double(b[i])
    }
    ma /= Double(n)
    mb /= Double(n)
    var va = 0.0
    var vb = 0.0
    var cov = 0.0
    for i in 0..<n {
        let da = Double(a[i]) - ma
        let db = Double(b[i]) - mb
        va += da * da
        vb += db * db
        cov += da * db
    }
    va /= Double(n)
    vb /= Double(n)
    cov /= Double(n)
    let c1 = (0.01 * 255) * (0.01 * 255)
    let c2 = (0.03 * 255) * (0.03 * 255)
    let num = (2 * ma * mb + c1) * (2 * cov + c2)
    let den = (ma * ma + mb * mb + c1) * (va + vb + c2)
    if den == 0 {
        return 0
    }
    return min(1, max(-1, num / den))
}

let gradeResidualLimit = 3.0

func channelMeanStd(_ hist: [Int], _ n: Int) -> (mean: Double, std: Double) {
    if n <= 0 {
        return (0, 0)
    }
    var sum = 0.0
    var sum2 = 0.0
    for i in 0..<hist.count {
        let count = Double(hist[i])
        sum += Double(i) * count
        sum2 += Double(i) * Double(i) * count
    }
    let mean = sum / Double(n)
    let variance = max(0, sum2 / Double(n) - mean * mean)
    return (mean, variance.squareRoot())
}

func channelHist(_ pic: Pic, _ channel: Int) -> [Int] {
    switch channel {
    case 0: return pic.histR
    case 1: return pic.histG
    default: return pic.histB
    }
}

func wasserstein(_ a: [Int], _ b: [Int], _ n: Int) -> Double {
    if n <= 0 {
        return 0
    }
    var ca = 0
    var cb = 0
    var acc = 0.0
    let bins = min(a.count, b.count)
    for i in 0..<bins {
        ca += a[i]
        cb += b[i]
        acc += abs(Double(ca - cb)) / Double(n)
    }
    return acc
}

func srgbToLinear(_ u: Double) -> Double {
    if u <= 0.04045 {
        return u / 12.92
    }
    return pow((u + 0.055) / 1.055, 2.4)
}

func rgbToLab(_ rgb: [Double]) -> (L: Double, a: Double, b: Double) {
    let r = srgbToLinear(rgb[0] / 255)
    let g = srgbToLinear(rgb[1] / 255)
    let b = srgbToLinear(rgb[2] / 255)
    let x = (0.4124564 * r + 0.3575761 * g + 0.1804375 * b) / 0.95047
    let y = 0.2126729 * r + 0.7151522 * g + 0.0721750 * b
    let z = (0.0193339 * r + 0.1191920 * g + 0.9503041 * b) / 1.08883
    func f(_ t: Double) -> Double {
        let delta = 6.0 / 29.0
        if t > delta * delta * delta {
            return pow(t, 1.0 / 3.0)
        }
        return t / (3 * delta * delta) + 4.0 / 29.0
    }
    let fx = f(x)
    let fy = f(y)
    let fz = f(z)
    return (116 * fy - 16, 500 * (fx - fy), 200 * (fy - fz))
}

func deltaE00(_ p: (L: Double, a: Double, b: Double), _ q: (L: Double, a: Double, b: Double)) -> Double {
    let c1 = hypot(p.a, p.b)
    let c2 = hypot(q.a, q.b)
    let cbar = (c1 + c2) / 2
    let cbar7 = pow(cbar, 7)
    let g = 0.5 * (1 - sqrt(cbar7 / (cbar7 + pow(25.0, 7))))
    let a1 = (1 + g) * p.a
    let a2 = (1 + g) * q.a
    let c1p = hypot(a1, p.b)
    let c2p = hypot(a2, q.b)
    func hue(_ a: Double, _ b: Double) -> Double {
        if abs(a) < 1e-12 && abs(b) < 1e-12 {
            return 0
        }
        let h = atan2(b, a) * 180 / .pi
        return h >= 0 ? h : h + 360
    }
    let h1 = hue(a1, p.b)
    let h2 = hue(a2, q.b)
    var dh = 0.0
    if c1p * c2p > 0 {
        let diff = h2 - h1
        if abs(diff) <= 180 {
            dh = diff
        } else if diff > 180 {
            dh = diff - 360
        } else {
            dh = diff + 360
        }
    }
    let dL = q.L - p.L
    let dC = c2p - c1p
    let dH = 2 * sqrt(c1p * c2p) * sin(dh * .pi / 360)
    var hbar = h1 + h2
    if c1p * c2p > 0 {
        if abs(h1 - h2) <= 180 {
            hbar = (h1 + h2) / 2
        } else if h1 + h2 < 360 {
            hbar = (h1 + h2 + 360) / 2
        } else {
            hbar = (h1 + h2 - 360) / 2
        }
    }
    let t = 1
        - 0.17 * cos((hbar - 30) * .pi / 180)
        + 0.24 * cos((2 * hbar) * .pi / 180)
        + 0.32 * cos((3 * hbar + 6) * .pi / 180)
        - 0.20 * cos((4 * hbar - 63) * .pi / 180)
    let dTheta = 30 * exp(-pow((hbar - 275) / 25, 2))
    let cbarp = (c1p + c2p) / 2
    let cbarp7 = pow(cbarp, 7)
    let rc = 2 * sqrt(cbarp7 / (cbarp7 + pow(25.0, 7)))
    let lbar = (p.L + q.L) / 2
    let sl = 1 + (0.015 * pow(lbar - 50, 2)) / sqrt(20 + pow(lbar - 50, 2))
    let sc = 1 + 0.045 * cbarp
    let sh = 1 + 0.015 * cbarp * t
    let rt = -sin(2 * dTheta * .pi / 180) * rc
    let dl = dL / sl
    let dc = dC / sc
    let dhue = dH / sh
    return sqrt(dl * dl + dc * dc + dhue * dhue + rt * dc * dhue)
}

func skinOf(_ pic: Pic) -> [Double]? {
    let request = VNDetectFaceRectanglesRequest()
    let handler = VNImageRequestHandler(cgImage: pic.image, options: [:])
    do {
        try handler.perform([request])
    } catch {
        return nil
    }
    let found = request.results ?? []
    guard let best = found.max(by: { a, b in
        a.boundingBox.width * a.boundingBox.height < b.boundingBox.width * b.boundingBox.height
    }) else {
        return nil
    }
    let rect = best.boundingBox
    guard let rgb = skinRGB(pic, box: [
        "x": Double(rect.origin.x),
        "y": Double(1 - rect.origin.y - rect.size.height),
        "w": Double(rect.size.width),
        "h": Double(rect.size.height),
    ]) else {
        return nil
    }
    return rgb.map { Double($0) }
}

func gradeJSON(_ path: Pic, _ ref: Pic) -> [String: Any] {
    var offset: [Double] = []
    var gain: [Double] = []
    var pathMean: [Double] = []
    var refMean: [Double] = []
    var rawGain: [Double] = []
    for channel in 0..<3 {
        let ps = channelMeanStd(channelHist(path, channel), path.n)
        let rs = channelMeanStd(channelHist(ref, channel), ref.n)
        pathMean.append(ps.mean)
        refMean.append(rs.mean)
        offset.append(r1(ps.mean - rs.mean))
        if ps.std < 0.5 && rs.std < 0.5 {
            rawGain.append(1)
            gain.append(1)
        } else {
            let ratio = min(99, ps.std / max(rs.std, 0.05))
            rawGain.append(ratio)
            gain.append(r2(ratio))
        }
    }
    var mapped = [[Int]](repeating: [Int](repeating: 0, count: 256), count: 3)
    let pixels = min(path.rgba.count, ref.rgba.count) / 4
    for i in 0..<pixels {
        let o = i * 4
        for channel in 0..<3 {
            var value = (Double(ref.rgba[o + channel]) - refMean[channel]) * rawGain[channel] + pathMean[channel]
            if value < 0 { value = 0 }
            if value > 255 { value = 255 }
            mapped[channel][Int(value.rounded())] += 1
        }
    }
    var worst = 0.0
    for channel in 0..<3 {
        worst = max(worst, wasserstein(channelHist(path, channel), mapped[channel], max(pixels, 1)))
    }
    let residual = r1(worst)
    var out: [String: Any] = [
        "offset": offset,
        "gain": gain,
        "delta_e": r1(deltaE00(rgbToLab(pathMean), rgbToLab(refMean))),
        "residual": residual,
        "linear": residual <= gradeResidualLimit,
    ]
    if let a = skinOf(path), let b = skinOf(ref), a.count == 3, b.count == 3 {
        out["skin_delta_e"] = r1(deltaE00(rgbToLab(a), rgbToLab(b)))
    }
    return out
}

func writePNG(_ image: CGImage, to path: String) throws {
    let url = URL(fileURLWithPath: path)
    guard let dest = CGImageDestinationCreateWithURL(url as CFURL, "public.png" as CFString, 1, nil) else {
        throw Fail(message: "cannot write frame")
    }
    CGImageDestinationAddImage(dest, image, nil)
    if !CGImageDestinationFinalize(dest) {
        throw Fail(message: "cannot write frame")
    }
}

func openFrame(path: String, at: Double) throws -> (CGImage, String, Int, Int, Double?, Double?) {
    let url = URL(fileURLWithPath: path)
    if let still = loadStill(url) {
        return (still.0, "image", still.1, still.2, nil, nil)
    }
    let video = try loadVideo(url, at: at)
    let duration: Double? = video.4 > 0 ? video.4 : nil
    return (video.0, "video", video.1, video.2, video.3, duration)
}

func visionJSON(_ image: CGImage, parts: Set<String>) -> [String: Any] {
    var out: [String: Any] = [:]
    var requests: [VNRequest] = []
    let classify = VNClassifyImageRequest()
    let text = VNRecognizeTextRequest()
    text.recognitionLevel = .fast
    text.usesLanguageCorrection = false
    let faces = VNDetectFaceRectanglesRequest()
    let humans = VNDetectHumanRectanglesRequest()
    let codes = VNDetectBarcodesRequest()
    if parts.contains("scene") {
        requests.append(classify)
    }
    if parts.contains("text") {
        requests.append(text)
        requests.append(codes)
    }
    if parts.contains("faces") {
        requests.append(faces)
        requests.append(humans)
    }
    if requests.isEmpty {
        return out
    }
    let handler = VNImageRequestHandler(cgImage: image, options: [:])
    do {
        try handler.perform(requests)
    } catch {
        out["vision_error"] = error.localizedDescription
        if parts.contains("faces") {
            out["faces"] = 0
            out["people"] = 0
        }
        return out
    }
    if parts.contains("scene"), let obs = classify.results {
        var scene: [[String: Any]] = []
        for item in obs where item.confidence >= 0.05 {
            scene.append(["label": item.identifier, "confidence": r2(Double(item.confidence))])
            if scene.count == 5 {
                break
            }
        }
        if !scene.isEmpty {
            out["scene"] = scene
        }
    }
    if parts.contains("text") {
        if let obs = text.results {
            var lines: [String] = []
            for item in obs {
                guard let line = item.topCandidates(1).first?.string else { continue }
                let trimmed = line.trimmingCharacters(in: .whitespacesAndNewlines)
                if trimmed.isEmpty {
                    continue
                }
                lines.append(String(trimmed.prefix(160)))
                if lines.count == 15 {
                    break
                }
            }
            if !lines.isEmpty {
                out["text"] = lines
            }
        }
        if let obs = codes.results {
            var values: [String] = []
            for item in obs {
                guard let payload = item.payloadStringValue else { continue }
                let trimmed = payload.trimmingCharacters(in: .whitespacesAndNewlines)
                if trimmed.isEmpty {
                    continue
                }
                values.append(String(trimmed.prefix(80)))
                if values.count == 5 {
                    break
                }
            }
            if !values.isEmpty {
                out["codes"] = values
            }
        }
    }
    if parts.contains("faces") {
        let found = faces.results ?? []
        let sorted = found.sorted {
            $0.boundingBox.width * $0.boundingBox.height > $1.boundingBox.width * $1.boundingBox.height
        }
        out["faces"] = sorted.count
        out["people"] = (humans.results ?? []).count
        var boxes: [[String: Any]] = []
        for item in sorted.prefix(8) {
            let r = item.boundingBox
            boxes.append([
                "x": r2(Double(r.origin.x)),
                "y": r2(Double(1 - r.origin.y - r.size.height)),
                "w": r2(Double(r.size.width)),
                "h": r2(Double(r.size.height)),
            ])
        }
        if !boxes.isEmpty {
            out["face_boxes"] = boxes
            out["skin_box"] = boxes[0]
        }
    }
    return out
}

func skinRGB(_ pic: Pic, box: [String: Any]) -> [Int]? {
    func num(_ key: String) -> Double? {
        if let v = box[key] as? Double { return v }
        if let v = box[key] as? NSNumber { return v.doubleValue }
        return nil
    }
    guard let x = num("x"), let y = num("y"), let bw = num("w"), let bh = num("h"), bw > 0, bh > 0 else {
        return nil
    }
    let x0 = min(pic.w - 1, max(0, Int((x * Double(pic.w)).rounded())))
    let y0 = min(pic.h - 1, max(0, Int((y * Double(pic.h)).rounded())))
    let x1 = min(pic.w, max(x0 + 1, Int(((x + bw) * Double(pic.w)).rounded())))
    let y1 = min(pic.h, max(y0 + 1, Int(((y + bh) * Double(pic.h)).rounded())))
    var sr = 0
    var sg = 0
    var sb = 0
    var n = 0
    for yy in y0..<y1 {
        for xx in x0..<x1 {
            let o = (yy * pic.w + xx) * 4
            sr += Int(pic.rgba[o])
            sg += Int(pic.rgba[o + 1])
            sb += Int(pic.rgba[o + 2])
            n += 1
        }
    }
    if n == 0 {
        return nil
    }
    return [whole(Double(sr) / Double(n)), whole(Double(sg) / Double(n)), whole(Double(sb) / Double(n))]
}

func sampleTimes(duration: Double, n: Int) -> [Double] {
    if duration <= 0 || n < 2 {
        return []
    }
    var out: [Double] = []
    for i in 0..<n {
        var t = duration * (Double(i) + 0.5) / Double(n)
        if t > duration - 0.04 {
            t = max(0, duration - 0.04)
        }
        out.append(t)
    }
    return out
}

func analyze(_ req: Request) throws -> [String: Any] {
    let path = req.path.trimmingCharacters(in: .whitespacesAndNewlines)
    if path.isEmpty {
        throw Fail(message: "path is required")
    }
    let wanted = Set(req.parts ?? ["color", "quality"])
    let at = req.at ?? 0
    let frame = try openFrame(path: path, at: at)
    let size = fitSize(frame.0)
    let pic = try render(frame.0, width: size.0, height: size.1)
    var out: [String: Any] = [
        "width": frame.2,
        "height": frame.3,
        "analyzed_width": pic.w,
        "analyzed_height": pic.h,
        "kind": frame.1,
    ]
    let ext = (path as NSString).pathExtension.lowercased()
    if !ext.isEmpty {
        out["ext"] = ext
    }
    if let moment = frame.4 {
        out["at"] = r3(moment)
    }
    if let duration = frame.5 {
        out["duration"] = r3(duration)
    }
    if wanted.contains("color") {
        out["color"] = colorJSON(pic)
    }
    if wanted.contains("quality") {
        out["quality"] = qualityJSON(pic, origW: frame.2, origH: frame.3)
    }
    let seen = visionJSON(pic.image, parts: wanted)
    for (key, value) in seen where key != "skin_box" {
        out[key] = value
    }
    if let box = seen["skin_box"] as? [String: Any], let rgb = skinRGB(pic, box: box) {
        out["skin_rgb"] = rgb
    }
    if frame.1 == "video", let duration = frame.5, let samples = req.samples, samples >= 2 {
        var rows: [[String: Any]] = []
        var hashes: [UInt64] = []
        var lumas: [Int] = []
        for t in sampleTimes(duration: duration, n: min(samples, 8)) {
            guard let extra = try? openFrame(path: path, at: t) else { continue }
            let extraSize = fitSize(extra.0)
            guard let extraPic = try? render(extra.0, width: extraSize.0, height: extraSize.1) else { continue }
            let mean = extraPic.n > 0 ? extraPic.sumY / Double(extraPic.n) : 0
            let luma = whole(mean)
            rows.append(["at": r3(extra.4 ?? t), "luma": luma])
            hashes.append(hash8(extraPic))
            lumas.append(luma)
        }
        if rows.count >= 2 {
            var motion = 0
            for i in 1..<hashes.count {
                motion = max(motion, hamming(hashes[i - 1], hashes[i]))
                let delta = abs(lumas[i] - lumas[i - 1])
                motion = max(motion, min(64, delta * 64 / 255))
            }
            out["samples"] = rows
            out["motion"] = motion
            out["changed"] = motion >= motionChanged
        }
    }
    if wanted.contains("compare") {
        let reference = (req.reference ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        if reference.isEmpty {
            throw Fail(message: "reference is required")
        }
        let other = try openFrame(path: reference, at: at)
        let refPic = try render(other.0, width: pic.w, height: pic.h)
        out["compare"] = [
            "psnr": r1(psnr(pic.luma, refPic.luma)),
            "ssim": r3(ssim(pic.luma, refPic.luma)),
            "grade": gradeJSON(pic, refPic),
        ]
        if let work = req.work, !work.isEmpty {
            try writePNG(pic.image, to: (work as NSString).appendingPathComponent("a.png"))
            try writePNG(refPic.image, to: (work as NSString).appendingPathComponent("b.png"))
        }
    }
    return out
}

let raw = FileHandle.standardInput.readDataToEndOfFile()
guard !raw.isEmpty, let req = try? JSONDecoder().decode(Request.self, from: raw) else {
    finishError("arguments must be an object")
}
do {
    let obj = try analyze(req)
    guard JSONSerialization.isValidJSONObject(obj),
          let data = try? JSONSerialization.data(withJSONObject: obj, options: [.sortedKeys]) else {
        finishError("cannot encode result")
    }
    FileHandle.standardOutput.write(data)
    FileHandle.standardOutput.write(Data([10]))
} catch let fail as Fail {
    finishError(fail.message)
} catch {
    finishError(error.localizedDescription)
}
