//! Writing Plex's indefbans.yml.

use std::fmt::Write as _;

pub const PLEX_HEADER: &str = "# Plex Indefinite Bans File
# Players with their UUID / IP / Usernames in here will be indefinitely banned until removed
# Use labels to organize the entries. Plex does not use these labels to decide who is banned.
# Choose any non-empty, unique label without dots (.), including numbers or names.
# Quote labels containing YAML punctuation, such as \"case: repeated evasion\".
# Each block can contain multiple related usernames, UUIDs, and IPs.
#
# If you want to get someone's UUID, use https://api.ashcon.app/mojang/v2/user/<username>
";

/// Appends one ban to out, with key as its label.
pub fn entry<S: AsRef<str>>(out: &mut String, key: &str, reason: &str, message: &str, users: &[S], uuids: &[S], ips: &[S]) {
    if is_plain_label(key) {
        out.push_str(key);
    } else {
        quoted(out, key);
    }
    out.push_str(":\n");
    if !reason.is_empty() {
        out.push_str("  reason: ");
        quoted(out, reason);
        out.push('\n');
    }
    if !message.is_empty() {
        out.push_str("  message: ");
        quoted(out, message);
        out.push('\n');
    }
    let list = |out: &mut String, name: &str, items: &[S], quote: fn(&str) -> bool| {
        if items.is_empty() {
            return;
        }
        out.push_str(name);
        for item in items {
            out.push_str("    - ");
            if quote(item.as_ref()) {
                quoted(out, item.as_ref());
            } else {
                out.push_str(item.as_ref());
            }
            out.push('\n');
        }
    };
    list(out, "  users:\n", users, |_| true);
    list(out, "  uuids:\n", uuids, |_| false);
    list(out, "  ips:\n", ips, |ip| ip.is_empty() || ip.starts_with('*') || ip.contains([':', ' ', '\t', '"', '\'', '\\', '#', '[', ']', '{', '}', ',', '&', '!', '|', '>', '%', '@', '`']));
}

/// Whether a label can be written without quotes and still be read back as the same string.
fn is_plain_label(s: &str) -> bool {
    let b = s.as_bytes();
    match b.first() {
        None => false,
        Some(b'0'..=b'9') => s == "0" || (b.len() <= 18 && b[0] != b'0' && b.iter().all(u8::is_ascii_digit)),
        Some(c) => {
            (c.is_ascii_alphabetic() || *c == b'_')
                && b.iter().all(|c| c.is_ascii_alphanumeric() || matches!(c, b'_' | b'-'))
                // YAML 1.1 reads these as booleans or null.
                && !matches!(s.to_ascii_lowercase().as_str(), "y" | "n" | "yes" | "no" | "true" | "false" | "on" | "off" | "null")
        }
    }
}

/// Appends s as a double-quoted YAML string.
fn quoted(out: &mut String, s: &str) {
    out.push('"');
    if s.bytes().all(|c| (0x20..0x7f).contains(&c) && c != b'\\' && c != b'"') {
        out.push_str(s);
    } else {
        for c in s.chars() {
            match c {
                '\\' => out.push_str("\\\\"),
                '"' => out.push_str("\\\""),
                '\n' => out.push_str("\\n"),
                '\r' => out.push_str("\\r"),
                '\t' => out.push_str("\\t"),
                '\x08' => out.push_str("\\b"),
                '\x0c' => out.push_str("\\f"),
                '\u{85}' => out.push_str("\\N"),
                '\u{2028}' => out.push_str("\\L"),
                '\u{2029}' => out.push_str("\\P"),
                c if (c as u32) < 0x20 || c == '\x7f' => {
                    let _ = write!(out, "\\x{:02x}", c as u32);
                }
                c => out.push(c),
            }
        }
    }
    out.push('"');
}
