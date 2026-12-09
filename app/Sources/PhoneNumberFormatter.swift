import Foundation
import PhoneNumberKit

/// 全球电话号码解析与格式化结果。
struct FormattedPhoneNumber: Equatable {
    let raw: String
    /// 各国国际标准展示格式（对齐 iPhone 通讯录习惯，如 "+86 138 0013 8000"、"+1 (213) 579-2576"）；无法识别时保留原样
    let displayInternational: String
    /// 紧凑 E.164 格式（如 "+8613800138000"）；无法识别时保留原样
    let compactE164: String
    /// 不含国家码的纯数字本地号码（如 "13800138000"、"09012345678"）；无法识别时为 nil
    let compactNational: String?
    /// 是否成功匹配全球电话号码规则
    let isRecognized: Bool

    static let empty = FormattedPhoneNumber(
        raw: "",
        displayInternational: "",
        compactE164: "",
        compactNational: nil,
        isRecognized: false)
}

/// 全球电话号码自动格式化工具：基于 PhoneNumberKit（Google libphonenumber 规则），
/// 并结合当前 SIM 卡 IMSI（MCC）与 ICCID（ITU-T E.118 冠码）自动推断无 + 国家码的归属国家。
final class PhoneNumberFormatter {
    static let shared = PhoneNumberFormatter()

    private let utility: PhoneNumberUtility

    init() {
        // 明确禁用 Contacts 框架查询，避免触发或依赖 macOS 通讯录权限。
        PhoneNumberUtility.canUseContactsFramework = false
        utility = PhoneNumberUtility()
    }

    func format(_ raw: String, imsi: String? = nil, iccid: String? = nil) -> FormattedPhoneNumber {
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return .empty }

        let normalized = normalizeInput(trimmed)
        let regionHint = inferRegion(imsi: imsi, iccid: iccid)
        let parsed = parseNumber(normalized, regionHint: regionHint)

        guard let parsed else {
            return FormattedPhoneNumber(
                raw: trimmed,
                displayInternational: trimmed,
                compactE164: trimmed,
                compactNational: nil,
                isRecognized: false)
        }

        let e164 = utility.format(parsed, toType: .e164)
        let nationalFormatted = utility.format(parsed, toType: .national)
        let display = formatAppleStyleInternational(
            parsed,
            e164: e164,
            nationalFormatted: nationalFormatted)
        let nationalDigits = nationalFormatted.filter(\.isNumber)
        return FormattedPhoneNumber(
            raw: trimmed,
            displayInternational: display,
            compactE164: e164,
            compactNational: nationalDigits.isEmpty ? nil : nationalDigits,
            isRecognized: true)
    }

    /// 对齐 iPhone / macOS 通讯录习惯：若国家本地格式以括号包裹区号且括号部分数字与 E.164 订阅号完全一致
    /// （如北美 +1 (213) 579-2576、巴西 +55 (11) 98765-4321、俄/哈 +7 (912) 345-67-89），保留区号括号；
    /// 否则保持标准国际格式（避免把中/日/英等国内前导 0 带入国际展示）。
    private func formatAppleStyleInternational(
        _ parsed: PhoneNumber,
        e164: String,
        nationalFormatted: String
    ) -> String {
        let countryPrefix = "+\(parsed.countryCode)"
        if e164.hasPrefix(countryPrefix) {
            let e164NationalDigits = String(e164.dropFirst(countryPrefix.count)).filter(\.isNumber)
            if let parenIndex = nationalFormatted.firstIndex(of: "(") {
                let parenthesizedBody = String(nationalFormatted[parenIndex...])
                if parenthesizedBody.filter(\.isNumber) == e164NationalDigits {
                    return "\(countryPrefix) \(parenthesizedBody)"
                }
            }
            // 俄罗斯/哈萨克斯坦（+7）部分 libphonenumber 规则不带括号，对齐 iPhone 展示为 +7 (XXX) XXX-XX-XX
            if parsed.countryCode == 7, e164NationalDigits.count == 10 {
                let intl = utility.format(parsed, toType: .international)
                let prefixWithSpace = "\(countryPrefix) "
                if intl.hasPrefix(prefixWithSpace) {
                    let rest = String(intl.dropFirst(prefixWithSpace.count))
                    if let firstSpace = rest.firstIndex(of: " ") {
                        let area = rest[..<firstSpace]
                        let subscriber = rest[rest.index(after: firstSpace)...]
                        if area.count == 3, area.allSatisfy(\.isNumber) {
                            return "\(countryPrefix) (\(area)) \(subscriber)"
                        }
                    }
                }
            }
        }
        return utility.format(parsed, toType: .international)
    }

    func inferRegion(imsi: String?, iccid: String?) -> String? {
        if let region = regionFromIMSI(imsi) {
            return region
        }
        return regionFromICCID(iccid)
    }

    // MARK: - 解析

    private func parseNumber(_ normalized: String, regionHint: String?) -> PhoneNumber? {
        if normalized.hasPrefix("+") {
            return try? utility.parse(normalized)
        }

        let digitsOnly = normalized.filter(\.isNumber)

        if let regionHint {
            if let parsed = try? utility.parse(normalized, withRegion: regionHint) {
                return parsed
            }
            if digitsOnly.count >= 8, !digitsOnly.hasPrefix("0"),
               let parsed = try? utility.parse("+" + digitsOnly) {
                return parsed
            }
            return nil
        }

        if digitsOnly.count >= 8, !digitsOnly.hasPrefix("0"),
           let parsed = try? utility.parse("+" + digitsOnly) {
            return parsed
        }
        return try? utility.parse(normalized)
    }

    private func normalizeInput(_ input: String) -> String {
        var scalars = String.UnicodeScalarView()
        scalars.reserveCapacity(input.unicodeScalars.count)

        for scalar in input.unicodeScalars {
            switch scalar.value {
            case 0xFF10...0xFF19:
                // 全角数字 ０-９ -> ASCII 0-9
                if let ascii = UnicodeScalar(scalar.value - 0xFF10 + 0x30) {
                    scalars.append(ascii)
                }
            case 0xFF0B: // 全角 ＋
                scalars.append("+")
            case 0xFF0D, 0x2010, 0x2011, 0x2012, 0x2013, 0x2014, 0x2212: // 全角/排版短横线
                scalars.append("-")
            case 0xFF08:
                scalars.append("(")
            case 0xFF09:
                scalars.append(")")
            case 0x3000, 0x00A0: // 全角空格 / 不间断空格
                scalars.append(" ")
            default:
                scalars.append(scalar)
            }
        }

        var result = String(scalars).trimmingCharacters(in: .whitespacesAndNewlines)
        if result.hasPrefix("00") {
            let remainder = String(result.dropFirst(2))
            let digits = remainder.filter(\.isNumber)
            let allowed = remainder.allSatisfy { $0.isNumber || $0 == " " || $0 == "-" || $0 == "(" || $0 == ")" }
            if allowed, digits.count >= 7, !digits.hasPrefix("0") {
                result = "+" + remainder.trimmingCharacters(in: .whitespaces)
            }
        }
        return result
    }

    // MARK: - 归属国家/地区推断

    private func regionFromIMSI(_ imsi: String?) -> String? {
        guard let imsi else { return nil }
        let digits = imsi.trimmingCharacters(in: .whitespacesAndNewlines)
        guard digits.count >= 3 else { return nil }
        let mcc = String(digits.prefix(3))
        guard mcc.allSatisfy(\.isNumber) else { return nil }
        return Self.mccToRegion[mcc]
    }

    private func regionFromICCID(_ iccid: String?) -> String? {
        guard let iccid else { return nil }
        var cleaned = iccid.trimmingCharacters(in: .whitespacesAndNewlines)
        while cleaned.last == "F" || cleaned.last == "f" {
            cleaned.removeLast()
        }
        let digits = cleaned.filter(\.isNumber)
        // ITU-T E.118：电信卡 ICCID 以 MII "89" 开头，紧跟 1~3 位 E.164 国家码
        guard digits.hasPrefix("89"), digits.count >= 6 else { return nil }
        let afterMII = String(digits.dropFirst(2))

        // 北美 NANP 常见 ICCID 写作 8901...
        if afterMII.hasPrefix("01") {
            return utility.mainCountry(forCode: 1) ?? "US"
        }

        for length in [3, 2, 1] {
            guard afterMII.count >= length else { continue }
            let prefix = String(afterMII.prefix(length))
            guard !prefix.hasPrefix("0"), let code = UInt64(prefix) else { continue }
            if let region = utility.mainCountry(forCode: code) {
                return region
            }
        }
        return nil
    }

    /// ITU E.212 MCC -> ISO 3166-1 alpha-2 归属地区映射表
    private static let mccToRegion: [String: String] = [
        // 东亚与东南亚
        "460": "CN", "461": "CN",
        "454": "HK",
        "455": "MO",
        "466": "TW",
        "440": "JP", "441": "JP",
        "450": "KR",
        "525": "SG",
        "502": "MY",
        "520": "TH",
        "452": "VN",
        "515": "PH",
        "510": "ID",
        "456": "KH",
        "457": "LA",
        "414": "MM",
        "528": "BN",
        "428": "MN",
        // 南亚与大洋洲
        "404": "IN", "405": "IN", "406": "IN",
        "410": "PK",
        "470": "BD",
        "413": "LK",
        "429": "NP",
        "505": "AU",
        "530": "NZ",
        // 北美与拉美
        "310": "US", "311": "US", "312": "US", "313": "US", "314": "US", "315": "US", "316": "US",
        "302": "CA",
        "334": "MX",
        "724": "BR",
        "722": "AR",
        "730": "CL",
        "732": "CO",
        "716": "PE",
        "740": "EC",
        "748": "UY",
        "734": "VE",
        "714": "PA",
        "712": "CR",
        // 欧洲
        "234": "GB", "235": "GB",
        "262": "DE",
        "208": "FR",
        "222": "IT",
        "214": "ES",
        "204": "NL",
        "228": "CH",
        "232": "AT",
        "206": "BE",
        "240": "SE",
        "242": "NO",
        "238": "DK",
        "244": "FI",
        "274": "IS",
        "260": "PL",
        "272": "IE",
        "268": "PT",
        "202": "GR",
        "230": "CZ",
        "231": "SK",
        "216": "HU",
        "226": "RO",
        "284": "BG",
        "219": "HR",
        "293": "SI",
        "248": "EE",
        "247": "LV",
        "246": "LT",
        "270": "LU",
        "278": "MT",
        "280": "CY",
        "286": "TR",
        "250": "RU",
        "255": "UA",
        "257": "BY",
        "401": "KZ",
        // 中东与非洲
        "424": "AE", "430": "AE", "431": "AE",
        "420": "SA",
        "425": "IL",
        "427": "QA",
        "419": "KW",
        "422": "OM",
        "426": "BH",
        "416": "JO",
        "602": "EG",
        "604": "MA",
        "621": "NG",
        "639": "KE",
        "655": "ZA",
    ]
}
