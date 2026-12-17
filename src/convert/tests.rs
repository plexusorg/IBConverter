use super::parse::{fast_yaml, full_yaml, Reader};
use super::{convert, Options, Warning};

fn run(input: &str, opts: Options) -> (String, Vec<Warning>) {
    let mut out = Vec::new();
    let mut warnings = Vec::new();
    convert(&mut std::io::Cursor::new(input), &mut out, &Options { no_header: true, ..opts }, usize::MAX, &mut warnings).unwrap();
    (String::from_utf8(out).unwrap(), warnings)
}

/// Wherever the fast YAML reader reads something, it has to read the same bans from it as the
/// full YAML parser.
#[test]
fn fast_yaml_matches_full_parser() {
    const PIECES: &[&str] = &[
        "key", "Key With Spaces", "\"quoted\"", "'single'", "'it''s'", "\"esc\\taped\\u00e9\"", "\"\"", "1.2.3.4", "~", "null",
        "NULL", "true", "007", "a:b", "a#b", "-x", "[]", "[ ]", "{}", "&anchor x", "*alias", "!tag x", "|", ">", "x # comment",
        "username", "Name", "users", "uuid", "UUIDS", "ips", "ip", "reason", "message", "expiry", "2020-01-01", "1.2.3.4/8",
        "\"q\" # c", "'q'#c", "a: b", "- x", ":x", "?x", "\"unterminated", "'unterminated", "é", "\t", "\"\\x41\"", "\"\\N\"",
    ];
    let mut seed = 0x2545_f491_4f6c_dd1du64;
    let mut rand = |n: usize| {
        seed ^= seed << 13;
        seed ^= seed >> 7;
        seed ^= seed << 17;
        (seed % n as u64) as usize
    };
    let (mut fast, mut total) = (0, 0);
    for _ in 0..200_000 {
        let mut doc = String::new();
        for _ in 0..rand(8) {
            let indent = ["", "", "  ", "  ", "    ", " ", "\t"][rand(7)];
            let line = match rand(6) {
                0 => format!("{indent}{}:", PIECES[rand(PIECES.len())]),
                1 => format!("{indent}{}: {}", PIECES[rand(PIECES.len())], PIECES[rand(PIECES.len())]),
                2 => format!("{indent}- {}", PIECES[rand(PIECES.len())]),
                3 => format!("{indent}-"),
                4 => format!("{indent}# comment"),
                _ => String::new(),
            };
            doc += &line;
            doc += ["\n", "\n", "\r\n", "\r"][rand(4)];
        }
        total += 1;
        let mut r = Reader::new(false, 0);
        if fast_yaml(&doc, 1, &mut r).is_some() {
            fast += 1;
            let mut full = Reader::new(false, 0);
            full.root(full_yaml(&doc, 1).unwrap_or_else(|e| panic!("{e}:\n{doc}"))).unwrap();
            assert_eq!((r.out, r.pool, r.det), (full.out, full.pool, full.det), "read differently:\n{doc}");
        }
    }
    assert!(fast > total / 10, "the fast reader only read {fast} of {total}");
}

#[test]
fn converts_each_format() {
    let (out, w) = run("Steve:\n- 1.2.3.4\n- /5.6.7.8\n1.1.1.1: []\n", Options::default());
    assert_eq!(out, "Steve:\n  users:\n    - \"Steve\"\n  ips:\n    - 1.2.3.4\n    - 5.6.7.8\n\n\"1_1_1_1\":\n  ips:\n    - 1.1.1.1\n");
    assert_eq!(w.iter().map(ToString::to_string).collect::<Vec<_>>(), [
        "[Steve] changed IP \"/5.6.7.8\" to \"5.6.7.8\" so Plex accepts it",
        "[1.1.1.1] renamed label \"1.1.1.1\" to \"1_1_1_1\" so Plex accepts it",
    ]);

    let (out, w) = run("Notch:\n  uuid: 069A79F444E94726A5BEFCA90E38AAF5\n  ips: [10.0.*]\n  expiry: 2000-01-01\n", Options { include_expired: true, ..Options::default() });
    assert_eq!(out, "Notch:\n  users:\n    - \"Notch\"\n  uuids:\n    - 069a79f4-44e9-4726-a5be-fca90e38aaf5\n  ips:\n    - 10.0.*.*\n");
    assert_eq!(w.len(), 2);

    let (out, _) = run(r#"[{"username": "a", "ips": ["::ffff:1.2.3.4"]}, {"username": "a", "reason": "x\ny"}]"#, Options::default());
    assert_eq!(out, "a:\n  users:\n    - \"a\"\n  ips:\n    - 1.2.3.4\n\na-2:\n  reason: \"x\\ny\"\n  users:\n    - \"a\"\n");

    let (out, _) = run("a:\n  users: [x]\n  message: hi\n", Options { numeric_labels: true, ..Options::default() });
    assert_eq!(out, "0:\n  message: \"hi\"\n  users:\n    - \"x\"\n");
}

#[test]
fn skips_what_plex_cant_use() {
    let (out, w) = run("a:\n  ips: [nope]\n\"\": [1.2.3.4]\nc: &x 5.6.7.8\nb: *x\n", Options::default());
    assert_eq!(out, "a:\n  users:\n    - \"a\"\n\nc:\n  users:\n    - \"c\"\n  ips:\n    - 5.6.7.8\n");
    assert_eq!(w.iter().map(ToString::to_string).collect::<Vec<_>>(), [
        "[a] skipped IP \"nope\" because Plex can't read it",
        "[line 3] skipped entry with empty key",
        "[b] skipped entry with unsupported YAML structure",
    ]);
}
