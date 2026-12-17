//! Checking and cleaning up IPs, UUIDs, dates, and labels the way Plex expects them.

use std::borrow::Cow;
use std::net::{IpAddr, Ipv4Addr, Ipv6Addr};

/// The longest label Plex accepts (PunishmentManager.IndefiniteBan.MAX_LABEL_LENGTH).
pub const MAX_LABEL_LEN: usize = 122;

/// Trims white space, quickly when there's none at either end.
pub fn trim(s: &str) -> &str {
    match s.as_bytes() {
        [first, .., last] if first.is_ascii_graphic() && last.is_ascii_graphic() => s,
        [only] if only.is_ascii_graphic() => s,
        _ => s.trim(),
    }
}

/// Returns raw as a lowercase UUID with dashes. It accepts UUIDs with or without dashes.
pub fn normalize_uuid(raw: &str) -> Option<Cow<'_, str>> {
    let s = trim(raw);
    let b = s.as_bytes();
    let hex = |c: &u8| c.is_ascii_hexdigit();
    match b.len() {
        36 => {
            for (i, c) in b.iter().enumerate() {
                if !(if matches!(i, 8 | 13 | 18 | 23) { *c == b'-' } else { hex(c) }) {
                    return None;
                }
            }
            Some(if b.iter().any(u8::is_ascii_uppercase) { Cow::Owned(s.to_ascii_lowercase()) } else { Cow::Borrowed(s) })
        }
        32 if b.iter().all(hex) => {
            let l = s.to_ascii_lowercase();
            Some(Cow::Owned(format!("{}-{}-{}-{}-{}", &l[..8], &l[8..12], &l[12..16], &l[16..20], &l[20..])))
        }
        _ => None,
    }
}

/// Whether s is an IP, IP range, or wildcard Plex accepts.
pub fn is_ip(s: &str) -> bool {
    could_be_ip(s) && normalize_ip(s).is_some()
}

/// Quickly rules out strings, like most usernames, that can't be an IP.
fn could_be_ip(s: &str) -> bool {
    s.len() >= 3
        && s.bytes().all(|c| c.is_ascii_hexdigit() || matches!(c, b'.' | b':' | b'*' | b'/') || c <= b' ')
        && s.bytes().any(|c| c == b'.' || c == b':')
}

/// Checks an IP, CIDR range, or wildcard against Plex's BanIpRange rules, returning the cleaned-up
/// value and whether it changed. It also fixes two things found in old TotalFreedomMod files: short
/// wildcards like "192.0.*" become "192.0.*.*", and the leading slash of Java's
/// InetAddress.toString ("/192.0.2.1") is removed.
pub fn normalize_ip(raw: &str) -> Option<(Cow<'_, str>, bool)> {
    let mut s = trim(raw);
    let mut changed = false;
    if let Some(rest) = s.strip_prefix('/') {
        if rest.is_empty() || rest.contains('/') {
            return None;
        }
        (s, changed) = (rest, true);
    }
    // Most are plain IPv4 addresses, so check for that first.
    if is_canonical_ipv4(s) {
        return Some((Cow::Borrowed(s), changed));
    }
    let (mut star, mut slash, mut colon) = (false, false, false);
    for c in s.bytes() {
        star |= c == b'*';
        slash |= c == b'/';
        colon |= c == b':';
    }
    if star {
        if slash || colon {
            return None;
        }
        let parts = s.split('.').count();
        if !(2..=4).contains(&parts) || !s.split('.').all(|p| p == "*" || is_octet(p)) {
            return None;
        }
        if parts == 4 {
            return Some((Cow::Borrowed(s), changed));
        }
        // TFM's fuzzyIpMatch allowed "192.0.*" and "192.*", but Plex needs all four parts.
        if !s.ends_with(".*") {
            return None;
        }
        return Some((Cow::Owned(format!("{s}{}", if parts == 2 { ".*.*" } else { ".*" })), true));
    }
    if !slash {
        return colon.then(|| Some((Cow::Owned(parse_addr(s)?.to_string()), changed))).flatten();
    }
    let (host, bits) = s.split_once('/')?;
    if bits.contains('/') {
        return None;
    }
    if !colon {
        if !is_canonical_ipv4(host) {
            return None;
        }
        let (prefix, canonical) = prefix_bits(bits, 32)?;
        return Some((if canonical { Cow::Borrowed(s) } else { Cow::Owned(format!("{host}/{prefix}")) }, changed));
    }
    let addr = parse_addr(host)?;
    let (prefix, _) = prefix_bits(bits, if addr.is_ipv6() { 128 } else { 32 })?;
    Some((Cow::Owned(format!("{addr}/{prefix}")), changed))
}

/// Parses an IPv4 or IPv6 address, turning IPv4-mapped IPv6 addresses into IPv4 as Plex does.
fn parse_addr(s: &str) -> Option<IpAddr> {
    if !s.contains(':') {
        return s.parse::<Ipv4Addr>().ok().map(IpAddr::V4);
    }
    let a: Ipv6Addr = s.parse().ok()?;
    Some(a.to_ipv4_mapped().map_or(IpAddr::V6(a), IpAddr::V4))
}

/// Whether s is a dotted-quad IPv4 address with no leading zeros.
fn is_canonical_ipv4(s: &str) -> bool {
    let b = s.as_bytes();
    if !(7..=15).contains(&b.len()) {
        return false;
    }
    let (mut start, mut n) = (0, 0);
    for i in 0..=b.len() {
        if i == b.len() || b[i] == b'.' {
            n += 1;
            if n > 4 || !is_octet_bytes(&b[start..i]) {
                return false;
            }
            start = i + 1;
        }
    }
    n == 4
}

/// Whether p is a number from 0 to 255 with no leading zeros.
fn is_octet(p: &str) -> bool {
    is_octet_bytes(p.as_bytes())
}

fn is_octet_bytes(p: &[u8]) -> bool {
    let d = |c: &u8| c.is_ascii_digit();
    match p {
        [a] => d(a),
        [a, b] => d(a) && d(b) && *a != b'0',
        [a, b, c] => d(a) && d(b) && d(c) && *a != b'0' && (a - b'0') as u16 * 100 + ((b - b'0') * 10 + (c - b'0')) as u16 <= 255,
        _ => false,
    }
}

/// Parses a prefix length up to max, returning it and whether it was written canonically.
fn prefix_bits(s: &str, max: u32) -> Option<(u32, bool)> {
    let digits = s.strip_prefix('+').unwrap_or(s);
    if digits.is_empty() || !digits.bytes().all(|c| c.is_ascii_digit()) {
        return None;
    }
    let v = digits.trim_start_matches('0').parse::<u32>().unwrap_or(0);
    let long = digits.trim_start_matches('0').len() > 3;
    (!long && v <= max).then_some((v, digits.len() == s.len() && (digits.len() == 1 || !digits.starts_with('0'))))
}

/// An expiry date: when it is, in seconds since 1970, and its date as written.
#[derive(Clone, Copy, Debug, PartialEq)]
pub struct Expiry {
    pub unix: i64,
    pub date: (i32, u32, u32),
}

impl Expiry {
    pub fn date(&self) -> String {
        let (y, m, d) = self.date;
        if (0..=9999).contains(&y) {
            let digits = [y / 1000, y / 100 % 10, y / 10 % 10, y % 10, -1, m as i32 / 10, m as i32 % 10, -1, d as i32 / 10, d as i32 % 10];
            return digits.iter().map(|&n| if n < 0 { '-' } else { char::from(b'0' + n as u8) }).collect();
        }
        format!("{y:04}-{m:02}-{d:02}")
    }
}

/// Parses an expiry date like TotalFreedomMod writes, 2006-01-02, or a timestamp like
/// 2006-01-02T15:04:05, 2006-01-02 15:04:05, or 2006-01-02T15:04:05Z07:00.
pub fn parse_expiry(s: &str) -> Option<Expiry> {
    let b = s.as_bytes();
    let num = |r: std::ops::Range<usize>| -> Option<i64> {
        let d = b.get(r)?;
        d.iter().all(u8::is_ascii_digit).then(|| d.iter().fold(0, |a, c| a * 10 + i64::from(c - b'0')))
    };
    if b.len() < 10 || b[4] != b'-' || b[7] != b'-' {
        return None;
    }
    let (y, m, d) = (num(0..4)?, num(5..7)?, num(8..10)?);
    let leap = y % 4 == 0 && (y % 100 != 0 || y % 400 == 0);
    let days_in_month = [31, if leap { 29 } else { 28 }, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31];
    if !(1..=12).contains(&m) || d < 1 || d > days_in_month[m as usize - 1] {
        return None;
    }
    let mut secs = 0;
    let mut offset = 0;
    if b.len() > 10 {
        if !matches!(b[10], b'T' | b' ') || b.len() < 19 || b[13] != b':' || b[16] != b':' {
            return None;
        }
        let (h, mi, sec) = (num(11..13)?, num(14..16)?, num(17..19)?);
        if h > 23 || mi > 59 || sec > 59 {
            return None;
        }
        secs = h * 3600 + mi * 60 + sec;
        let mut i = 19;
        if b.get(i) == Some(&b'.') {
            i += 1;
            let start = i;
            while b.get(i).is_some_and(u8::is_ascii_digit) {
                i += 1;
            }
            if i == start {
                return None;
            }
        }
        match &b[i..] {
            [] => {}
            // Only RFC 3339 has a zone, and it needs the T.
            [b'Z'] if b[10] == b'T' => {}
            [sign @ (b'+' | b'-'), _, _, b':', _, _] if b[10] == b'T' => {
                let (oh, om) = (num(i + 1..i + 3)?, num(i + 4..i + 6)?);
                if oh > 23 || om > 59 {
                    return None;
                }
                offset = (oh * 3600 + om * 60) * if *sign == b'-' { -1 } else { 1 };
            }
            _ => return None,
        }
    }
    // Days from 1970-01-01 to y-m-d, from Howard Hinnant's days_from_civil.
    let yy = if m <= 2 { y - 1 } else { y };
    let era = yy.div_euclid(400);
    let yoe = yy - era * 400;
    let doy = (153 * ((m + 9) % 12) + 2) / 5 + d - 1;
    let days = era * 146097 + yoe * 365 + yoe / 4 - yoe / 100 + doy - 719468;
    Some(Expiry { unix: days * 86400 + secs - offset, date: (y as i32, m as u32, d as u32) })
}

/// Cleans candidate up into a label Plex accepts: no dots or line breaks, no space at either end,
/// and at most MAX_LABEL_LEN characters. Labels aren't made unique here.
pub fn sanitize_label(candidate: &str) -> Cow<'_, str> {
    let clean = |s: &str| !s.is_empty() && s.len() <= MAX_LABEL_LEN && s.trim().len() == s.len() && !s.contains(['.', '\n', '\r', '\u{85}', '\u{2028}', '\u{2029}']);
    if clean(candidate) {
        return Cow::Borrowed(candidate);
    }
    let fixed: String = candidate
        .trim()
        .chars()
        .map(|c| match c {
            '\n' | '\r' | '\u{85}' | '\u{2028}' | '\u{2029}' => ' ',
            '.' => '_',
            c => c,
        })
        .collect();
    let fixed = fixed.trim();
    Cow::Owned(truncate_chars(if fixed.is_empty() { "ban" } else { fixed }, MAX_LABEL_LEN).to_owned())
}

pub fn truncate_chars(s: &str, max: usize) -> &str {
    s.char_indices().nth(max).map_or(s, |(i, _)| &s[..i])
}

/// Quotes s like Go's %q, for warnings.
pub fn quote(s: &str) -> String {
    let mut out = String::with_capacity(s.len() + 2);
    out.push('"');
    for c in s.chars() {
        match c {
            '"' => out.push_str("\\\""),
            '\\' => out.push_str("\\\\"),
            '\x07' => out.push_str("\\a"),
            '\x08' => out.push_str("\\b"),
            '\x0c' => out.push_str("\\f"),
            '\n' => out.push_str("\\n"),
            '\r' => out.push_str("\\r"),
            '\t' => out.push_str("\\t"),
            '\x0b' => out.push_str("\\v"),
            c if (c as u32) < 0x80 && c.is_control() => out.push_str(&format!("\\x{:02x}", c as u32)),
            c if c.is_control() || (c.is_whitespace() && c != ' ') || matches!(c, '\u{ad}' | '\u{200b}'..='\u{200f}' | '\u{2028}'..='\u{202e}' | '\u{2060}'..='\u{2064}' | '\u{feff}') => {
                out.push_str(&if (c as u32) < 0x10000 { format!("\\u{:04x}", c as u32) } else { format!("\\U{:08x}", c as u32) })
            }
            c => out.push(c),
        }
    }
    out.push('"');
    out
}

/// Compares two strings ignoring case, like Go's strings.EqualFold.
pub fn eq_fold(a: &str, b: &str) -> bool {
    a.eq_ignore_ascii_case(b) || (!a.is_ascii() || !b.is_ascii()) && a.chars().flat_map(char::to_lowercase).eq(b.chars().flat_map(char::to_lowercase))
}
