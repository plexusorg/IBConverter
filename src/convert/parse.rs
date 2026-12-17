//! Reading ban files into a small tree of [`Node`]s, then into [`Raw`] bans.
//!
//! Block-style YAML, which is what TotalFreedomMod writes, goes through a fast line-based reader
//! that handles the simple subset those files use and gives up on anything else, which then goes
//! to saphyr, a complete YAML parser. JSON is cut into its top-level items, which serde_json reads
//! in parallel.

use std::borrow::Cow;

use saphyr_parser::{Event, Parser, ScalarStyle, Span, StrInput};
use serde::de::{self, Deserialize, Deserializer, MapAccess, SeqAccess, Visitor};

use super::normalize::{is_ip, parse_expiry, Expiry};
use super::Warning;

/// A parsed YAML or JSON value. Scalars keep their text as written.
#[derive(Debug, PartialEq)]
pub enum Node<'a> {
    Null,
    Str(Cow<'a, str>),
    Seq(Vec<Node<'a>>),
    Map(Vec<(Cow<'a, str>, usize, Node<'a>)>), // key, line of the key, value
    Other,                                     // an alias, which bans can't use
}

// ---------------------------------------------------------------------------------------------
// Fast YAML reader

/// Reads a block mapping of the kind ban files use. It returns None, rather than guessing, for
/// anything outside the simple subset it knows, such as anchors, tags, flow collections, block
/// scalars, and scalars that span lines.
pub fn fast_yaml(text: &str, first_line: usize) -> Option<Node<'_>> {
    let mut r = Lines { text, pos: 0, line: first_line, peeked: None, cr: memchr::memchr(b'\r', text.as_bytes()).is_some() };
    let root = match r.map(0)? {
        Node::Map(pairs) if pairs.is_empty() => Node::Null,
        root => root,
    };
    r.peek()?.is_none().then_some(root)
}

#[derive(Clone, Copy)]
struct Line<'a> {
    indent: usize,
    content: &'a str,
    number: usize,
    next_pos: usize,
    next_line: usize,
}

struct Lines<'a> {
    text: &'a str,
    pos: usize,
    line: usize,
    peeked: Option<Option<Line<'a>>>,
    cr: bool, // whether text has a \r anywhere
}

impl<'a> Lines<'a> {
    /// The next line with content, skipping blank lines and comments. Some(None) is the end.
    fn peek(&mut self) -> Option<Option<Line<'a>>> {
        if let Some(l) = self.peeked {
            return Some(l);
        }
        let (mut pos, mut number) = (self.pos, self.line);
        let found = loop {
            if pos >= self.text.len() {
                break None;
            }
            let end = memchr::memchr(b'\n', &self.text.as_bytes()[pos..]).map_or(self.text.len(), |i| pos + i);
            let mut line = &self.text[pos..end];
            let this = number;
            (pos, number) = (end + 1, number + 1);
            if self.cr {
                line = line.strip_suffix('\r').unwrap_or(line);
                if line.contains('\r') {
                    return None; // a lone \r breaks lines too
                }
            }
            let content = line.trim_start_matches(' ');
            if content.is_empty() || content.starts_with('#') {
                continue;
            }
            if content.starts_with('\t') {
                let rest = content.trim_start_matches([' ', '\t']);
                if rest.is_empty() || rest.starts_with('#') {
                    continue;
                }
                return None; // tabs can't indent YAML
            }
            break Some(Line { indent: line.len() - content.len(), content, number: this, next_pos: pos, next_line: number });
        };
        self.peeked = Some(found);
        Some(found)
    }

    fn advance(&mut self, l: Line<'a>) {
        (self.pos, self.line, self.peeked) = (l.next_pos, l.next_line, None);
    }

    fn map(&mut self, indent: usize) -> Option<Node<'a>> {
        let mut pairs = Vec::with_capacity(if indent == 0 { self.text.len() / 64 } else { 6 });
        while let Some(l) = self.peek()? {
            if l.indent < indent {
                break;
            }
            if l.indent > indent || is_seq_item(l.content) {
                return None;
            }
            let (key, rest) = key(l.content)?;
            self.advance(l);
            pairs.push((key, l.number, self.value(rest, indent, true)?));
        }
        Some(Node::Map(pairs))
    }

    fn seq(&mut self, indent: usize, in_map: bool) -> Option<Node<'a>> {
        let mut items = Vec::new();
        while let Some(l) = self.peek()? {
            if l.indent < indent || (in_map && !is_seq_item(l.content)) {
                break;
            }
            if l.indent > indent || !is_seq_item(l.content) {
                return None;
            }
            self.advance(l);
            items.push(self.value(&l.content[1..], indent, false)?);
        }
        Some(Node::Seq(items))
    }

    /// Reads the value after "key:" or "-", on the same line or the lines below.
    fn value(&mut self, rest: &'a str, indent: usize, in_map: bool) -> Option<Node<'a>> {
        let next = |r: &mut Self| r.peek().map(|l| l.filter(|l| l.indent > indent || (in_map && l.indent == indent && is_seq_item(l.content))));
        if let Some(v) = scalar(rest)? {
            return next(self)?.is_none().then_some(v); // more lines would continue the scalar
        }
        match next(self)? {
            Some(l) if is_seq_item(l.content) => self.seq(l.indent, l.indent == indent),
            Some(l) => self.map(l.indent),
            None => Some(Node::Null),
        }
    }
}

fn is_seq_item(s: &str) -> bool {
    s.starts_with('-') && matches!(s.as_bytes().get(1), None | Some(b' ' | b'\t'))
}

/// Splits "key: rest" into its key and the rest of the line.
fn key(s: &str) -> Option<(Cow<'_, str>, &str)> {
    let (key, after) = match s.as_bytes()[0] {
        b'"' => {
            let (k, t) = double_quoted(s)?;
            (k, t.trim_start_matches([' ', '\t']))
        }
        b'\'' => {
            let (k, t) = single_quoted(s)?;
            (k, t.trim_start_matches([' ', '\t']))
        }
        b'-' | b'?' | b':' | b',' | b'[' | b']' | b'{' | b'}' | b'#' | b'&' | b'*' | b'!' | b'|' | b'>' | b'%' | b'@' | b'`' => return None,
        _ => {
            let b = s.as_bytes();
            let mut colon = 0;
            loop {
                match b.get(colon)? {
                    b':' if matches!(b.get(colon + 1), None | Some(b' ' | b'\t')) => break,
                    b'#' if matches!(b[colon - 1], b' ' | b'\t') => return None, // a comment, with no colon before it
                    _ => colon += 1,
                }
            }
            (Cow::Borrowed(s[..colon].trim_end_matches([' ', '\t'])), &s[colon..])
        }
    };
    let rest = after.strip_prefix(':')?;
    matches!(rest.as_bytes().first(), None | Some(b' ' | b'\t')).then_some((key, rest))
}

/// Reads the scalar that ends a line. Some(None) means there's nothing there.
fn scalar(rest: &str) -> Option<Option<Node<'_>>> {
    let s = rest.trim_start_matches([' ', '\t']);
    let Some(&c) = s.as_bytes().first() else { return Some(None) };
    let (node, tail) = match c {
        b'#' => return Some(None),
        b'"' => double_quoted(s).map(|(v, t)| (Node::Str(v), t))?,
        b'\'' => single_quoted(s).map(|(v, t)| (Node::Str(v), t))?,
        b'[' => (Node::Seq(Vec::new()), s[1..].trim_start_matches([' ', '\t']).strip_prefix(']')?),
        b'&' | b'*' | b'!' | b'|' | b'>' | b'{' | b'}' | b']' | b'?' | b'%' | b'@' | b'`' | b',' => return None,
        b'-' | b':' if matches!(s.as_bytes().get(1), None | Some(b' ' | b'\t')) => return None,
        _ => {
            let b = s.as_bytes();
            let mut end = b.len();
            for i in 0..b.len() {
                match b[i] {
                    b'#' if matches!(b[i - 1], b' ' | b'\t') => {
                        end = i;
                        break;
                    }
                    b':' if matches!(b.get(i + 1), None | Some(b' ' | b'\t')) => return None,
                    _ => {}
                }
            }
            let v = s[..end].trim_end_matches([' ', '\t']);
            let node = if matches!(v, "~" | "null" | "Null" | "NULL") { Node::Null } else { Node::Str(Cow::Borrowed(v)) };
            return Some(Some(node));
        }
    };
    let t = tail.trim_start_matches([' ', '\t']);
    (t.is_empty() || (t.starts_with('#') && t.len() < tail.len())).then_some(Some(node))
}

/// Reads a "double-quoted" scalar that ends on the same line, returning it and what follows.
fn double_quoted(s: &str) -> Option<(Cow<'_, str>, &str)> {
    let b = s.as_bytes();
    let end = memchr::memchr2(b'"', b'\\', &b[1..])? + 1;
    if b[end] == b'"' {
        return Some((Cow::Borrowed(&s[1..end]), &s[end + 1..]));
    }
    let mut out = String::from(&s[1..end]);
    let mut chars = s[end..].char_indices();
    while let Some((i, c)) = chars.next() {
        match c {
            '"' => return Some((Cow::Owned(out), &s[end + i + 1..])),
            '\\' => {
                let (_, e) = chars.next()?;
                let mut hex = |n: usize| (0..n).map(|_| chars.next().and_then(|(_, h)| h.to_digit(16))).try_fold(0u32, |a, d| Some(a * 16 + d?)).and_then(char::from_u32);
                out.push(match e {
                    '0' => '\0',
                    'a' => '\x07',
                    'b' => '\x08',
                    't' | '\t' => '\t',
                    'n' => '\n',
                    'v' => '\x0b',
                    'f' => '\x0c',
                    'r' => '\r',
                    'e' => '\x1b',
                    ' ' | '"' | '/' | '\\' => e,
                    'N' => '\u{85}',
                    '_' => '\u{a0}',
                    'L' => '\u{2028}',
                    'P' => '\u{2029}',
                    'x' => hex(2)?,
                    'u' => hex(4)?,
                    'U' => hex(8)?,
                    _ => return None,
                });
            }
            c => out.push(c),
        }
    }
    None
}

/// Reads a 'single-quoted' scalar that ends on the same line, returning it and what follows.
fn single_quoted(s: &str) -> Option<(Cow<'_, str>, &str)> {
    let mut start = 1;
    let mut owned: Option<String> = None;
    loop {
        let q = start + s[start..].find('\'')?;
        if s.as_bytes().get(q + 1) != Some(&b'\'') {
            let v = match owned {
                Some(mut o) => {
                    o.push_str(&s[start..q]);
                    Cow::Owned(o)
                }
                None => Cow::Borrowed(&s[1..q]),
            };
            return Some((v, &s[q + 1..]));
        }
        owned.get_or_insert_with(String::new).push_str(&s[start..=q]); // '' is a quote
        start = q + 2;
    }
}

// ---------------------------------------------------------------------------------------------
// Full YAML, through saphyr

/// Reads the first YAML document in text, or Null for an empty one.
pub fn full_yaml(text: &str, first_line: usize) -> Result<Node<'_>, String> {
    let mut p = Parser::new_from_str(text);
    loop {
        match next(&mut p)?.0 {
            Event::StreamStart | Event::DocumentStart(_) => {}
            Event::StreamEnd | Event::DocumentEnd => return Ok(Node::Null),
            ev => return build(&mut p, ev, first_line - 1),
        }
    }
}

fn next<'a>(p: &mut Parser<'a, StrInput<'a>>) -> Result<(Event<'a>, Span), String> {
    match p.next_event() {
        Some(Ok(ev)) => Ok(ev),
        Some(Err(e)) => Err(format!("line {}, column {}: {}", e.marker().line(), e.marker().col() + 1, e.info())),
        None => Err("unexpected end of file".into()),
    }
}

fn build<'a>(p: &mut Parser<'a, StrInput<'a>>, ev: Event<'a>, line_offset: usize) -> Result<Node<'a>, String> {
    Ok(match ev {
        Event::Scalar(v, style, _, tag) => {
            let null = match &tag {
                Some(t) => t.is_yaml_core_schema() && t.suffix == "null",
                None => style == ScalarStyle::Plain && matches!(&*v, "" | "~" | "null" | "Null" | "NULL"),
            };
            if null { Node::Null } else { Node::Str(v) }
        }
        Event::SequenceStart(..) => {
            let mut items = Vec::new();
            loop {
                match next(p)?.0 {
                    Event::SequenceEnd => break Node::Seq(items),
                    ev => items.push(build(p, ev, line_offset)?),
                }
            }
        }
        Event::MappingStart(..) => {
            let mut pairs = Vec::new();
            loop {
                let (ev, span) = next(p)?;
                let key = match ev {
                    Event::MappingEnd => break Node::Map(pairs),
                    Event::Scalar(k, ..) => k,
                    ev => {
                        build(p, ev, line_offset)?;
                        Cow::Borrowed("")
                    }
                };
                let value = next(p)?.0;
                pairs.push((key, span.start.line() + line_offset, build(p, value, line_offset)?));
            }
        }
        _ => Node::Other,
    })
}

// ---------------------------------------------------------------------------------------------
// JSON

/// A top-level item of a JSON object or array: its key (with the key's byte offset) and its value.
pub struct JsonItem<'a> {
    pub key: Option<(Cow<'a, str>, usize)>,
    pub value: &'a str,
}

/// Cuts a JSON object or array into its items without reading them, so they can be read in
/// parallel. It returns None if text isn't a JSON object or array.
pub fn json_items(text: &str) -> Option<(bool, Vec<JsonItem<'_>>)> {
    let b = text.as_bytes();
    let ws = |mut i: usize| {
        while i < b.len() && matches!(b[i], b' ' | b'\t' | b'\n' | b'\r') {
            i += 1;
        }
        i
    };
    // The end of the string that starts at i.
    let string_end = |mut i: usize| -> Option<usize> {
        loop {
            i += 1 + memchr::memchr2(b'"', b'\\', b.get(i + 1..)?)?;
            if b[i] == b'"' {
                return Some(i + 1);
            }
            i += 1;
        }
    };
    let mut i = ws(0);
    let close = match b.get(i)? {
        b'{' => b'}',
        b'[' => b']',
        _ => return None,
    };
    let mut items = Vec::new();
    i = ws(i + 1);
    if b.get(i) == Some(&close) {
        return (ws(i + 1) == b.len()).then_some((close == b']', items));
    }
    loop {
        let mut key = None;
        if close == b'}' {
            if b.get(i) != Some(&b'"') {
                return None;
            }
            let end = string_end(i)?;
            let k: JsonStr = serde_json::from_str(&text[i..end]).ok()?;
            key = Some((k.0, i));
            i = ws(end);
            if b.get(i) != Some(&b':') {
                return None;
            }
            i = ws(i + 1);
        }
        let start = i;
        let mut depth = 0usize;
        while i < b.len() {
            match b[i] {
                b'"' => {
                    i = string_end(i)?;
                    if depth == 0 {
                        break;
                    }
                    continue;
                }
                b'{' | b'[' => depth += 1,
                b'}' | b']' if depth > 0 => {
                    depth -= 1;
                    if depth == 0 {
                        i += 1;
                        break;
                    }
                }
                b',' | b'}' | b']' | b' ' | b'\t' | b'\n' | b'\r' if depth == 0 => break,
                _ => {}
            }
            i += 1;
        }
        if depth > 0 || i == start {
            return None;
        }
        items.push(JsonItem { key, value: &text[start..i] });
        i = ws(i);
        match b.get(i)? {
            b',' => i = ws(i + 1),
            &c if c == close => return (ws(i + 1) == b.len()).then_some((close == b']', items)),
            _ => return None,
        }
    }
}

/// A JSON string that borrows from the input when it has no escapes.
struct JsonStr<'a>(Cow<'a, str>);

impl<'de: 'a, 'a> Deserialize<'de> for JsonStr<'a> {
    fn deserialize<D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        match Node::deserialize(d)? {
            Node::Str(s) => Ok(JsonStr(s)),
            _ => Err(de::Error::custom("expected a string")),
        }
    }
}

impl<'de: 'a, 'a> Deserialize<'de> for Node<'a> {
    fn deserialize<D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        struct V;
        impl<'de> Visitor<'de> for V {
            type Value = Node<'de>;
            fn expecting(&self, f: &mut std::fmt::Formatter) -> std::fmt::Result {
                f.write_str("a JSON value")
            }
            fn visit_borrowed_str<E>(self, v: &'de str) -> Result<Node<'de>, E> {
                Ok(Node::Str(Cow::Borrowed(v)))
            }
            fn visit_str<E>(self, v: &str) -> Result<Node<'de>, E> {
                Ok(Node::Str(Cow::Owned(v.to_owned())))
            }
            fn visit_string<E>(self, v: String) -> Result<Node<'de>, E> {
                Ok(Node::Str(Cow::Owned(v)))
            }
            fn visit_bool<E>(self, v: bool) -> Result<Node<'de>, E> {
                Ok(Node::Str(Cow::Borrowed(if v { "true" } else { "false" })))
            }
            fn visit_i64<E>(self, v: i64) -> Result<Node<'de>, E> {
                Ok(Node::Str(Cow::Owned(v.to_string())))
            }
            fn visit_u64<E>(self, v: u64) -> Result<Node<'de>, E> {
                Ok(Node::Str(Cow::Owned(v.to_string())))
            }
            fn visit_f64<E>(self, v: f64) -> Result<Node<'de>, E> {
                Ok(Node::Str(Cow::Owned(v.to_string())))
            }
            fn visit_unit<E>(self) -> Result<Node<'de>, E> {
                Ok(Node::Null)
            }
            fn visit_seq<A: SeqAccess<'de>>(self, mut seq: A) -> Result<Node<'de>, A::Error> {
                let mut items = Vec::new();
                while let Some(n) = seq.next_element()? {
                    items.push(n);
                }
                Ok(Node::Seq(items))
            }
            fn visit_map<A: MapAccess<'de>>(self, mut map: A) -> Result<Node<'de>, A::Error> {
                let mut pairs = Vec::new();
                while let Some(JsonStr(k)) = map.next_key()? {
                    pairs.push((k, 0, map.next_value()?));
                }
                Ok(Node::Map(pairs))
            }
        }
        d.deserialize_any(V)
    }
}

// ---------------------------------------------------------------------------------------------
// From nodes to bans

/// A ban as read from the file, before it's checked and cleaned up for Plex.
#[derive(Default)]
pub struct Ban<'a> {
    pub key: Cow<'a, str>,
    pub users: Vec<Cow<'a, str>>,
    pub uuids: Vec<Cow<'a, str>>,
    pub ips: Vec<Cow<'a, str>>,
    pub reason: Cow<'a, str>,
    pub message: Cow<'a, str>,
    pub expiry: Option<Expiry>,
    pub warnings: Vec<Warning>,
    /// The ban has no username field, so its key might be the username.
    pub key_may_name: bool,
    pub null_username: bool,
}

pub enum Raw<'a> {
    Ban(Ban<'a>),
    Skipped(Warning),
}

/// What the file looks like so far, to tell which format it is.
#[derive(Clone, Copy, Default)]
pub struct Detector {
    pub json: bool,
    pub list_entry: bool,
    pub map_entry: bool,
    pub expiry: bool,
    pub json_object: bool,
    pub plex_fields: bool,
}

impl Detector {
    pub fn merge(mut self, o: Detector) -> Detector {
        self.list_entry |= o.list_entry;
        self.map_entry |= o.map_entry;
        self.expiry |= o.expiry;
        self.json_object |= o.json_object;
        self.plex_fields |= o.plex_fields;
        self
    }
}

/// Turns parsed nodes into bans, noting what it sees in det.
pub struct Reader<'a> {
    pub det: Detector,
    pub out: Vec<Raw<'a>>,
}

impl<'a> Reader<'a> {
    pub fn new(json: bool, size_hint: usize) -> Self {
        Reader { det: Detector { json, ..Detector::default() }, out: Vec::with_capacity(size_hint) }
    }

    /// Reads the bans in a whole document.
    pub fn root(&mut self, root: Node<'a>) -> Result<(), String> {
        match root {
            Node::Map(pairs) => pairs.into_iter().for_each(|(k, line, v)| self.entry(k, line, v)),
            Node::Seq(items) => {
                self.det.json_object |= self.det.json;
                for (i, item) in items.into_iter().enumerate() {
                    self.list_item(i + 1, item);
                }
            }
            Node::Null => {}
            _ => return Err("this doesn't look like a ban file; expected a list of bans keyed by name, or a JSON array of bans".into()),
        }
        Ok(())
    }

    /// Reads one item of a top-level list.
    pub fn list_item(&mut self, index: usize, item: Node<'a>) {
        match item {
            Node::Map(fields) => {
                let ban = self.object(Cow::Borrowed(""), fields);
                self.out.push(Raw::Ban(ban));
            }
            _ => self.out.push(Raw::Skipped(Warning::new(format!("#{index}"), "skipped an item in the list that isn't a ban"))),
        }
    }

    /// Reads one entry of a top-level mapping.
    pub fn entry(&mut self, key: Cow<'a, str>, line: usize, value: Node<'a>) {
        let key = trim_cow(key);
        if key.is_empty() {
            self.out.push(Raw::Skipped(Warning::new(format!("line {line}"), "skipped entry with empty key")));
            return;
        }
        let ban = match value {
            Node::Map(fields) => {
                self.det.map_entry = true;
                self.det.json_object |= self.det.json;
                self.object(key, fields)
            }
            Node::Seq(_) | Node::Null | Node::Str(_) => {
                self.det.list_entry = true;
                let mut ban = Ban { key: key.clone(), ..Ban::default() };
                if is_ip(&key) {
                    ban.ips.push(key);
                } else {
                    ban.users.push(key);
                }
                string_list(&mut ban.ips, value);
                ban
            }
            Node::Other => {
                self.out.push(Raw::Skipped(Warning::new(key.into_owned(), "skipped entry with unsupported YAML structure")));
                return;
            }
        };
        self.out.push(Raw::Ban(ban));
    }

    fn object(&mut self, key: Cow<'a, str>, fields: Vec<(Cow<'a, str>, usize, Node<'a>)>) -> Ban<'a> {
        let mut ban = Ban { key, ..Ban::default() };
        let (mut saw_users, mut null_username) = (false, false);
        for (name, _, v) in fields {
            let mut buf = [0u8; 9];
            let name = name.trim();
            let lower = if name.len() <= 9 && name.is_ascii() {
                buf[..name.len()].copy_from_slice(name.as_bytes());
                buf[..name.len()].make_ascii_lowercase();
                std::str::from_utf8(&buf[..name.len()]).unwrap_or("")
            } else {
                "" // no field name is that long
            };
            match lower {
                "username" | "user" | "name" => match v {
                    Node::Null => null_username = true,
                    Node::Str(u) => {
                        let u = trim_cow(u);
                        if !u.is_empty() {
                            ban.users.push(u);
                            saw_users = true;
                        }
                    }
                    _ => {}
                },
                "users" | "usernames" => {
                    self.det.plex_fields = true;
                    saw_users = true;
                    string_list(&mut ban.users, v);
                }
                "uuid" => match v {
                    Node::Str(u) => {
                        let u = trim_cow(u);
                        if !u.is_empty() {
                            ban.uuids.push(u);
                        }
                    }
                    v @ Node::Seq(_) => string_list(&mut ban.uuids, v),
                    _ => {}
                },
                "uuids" => {
                    self.det.plex_fields = true;
                    string_list(&mut ban.uuids, v);
                }
                "ips" | "ip" => string_list(&mut ban.ips, v),
                "reason" => {
                    if let Node::Str(r) = v {
                        ban.reason = trim_cow(r);
                    }
                }
                "message" => {
                    self.det.plex_fields = true;
                    if let Node::Str(m) = v {
                        ban.message = m;
                    }
                }
                "expiry" | "expires" => {
                    self.det.expiry = true;
                    if let Node::Str(d) = v {
                        let d = d.trim();
                        if !d.is_empty() {
                            match parse_expiry(d) {
                                Some(e) => ban.expiry = Some(e),
                                None => ban.warnings.push(Warning::new(
                                    ban.key.to_string(),
                                    format!("couldn't read expiry date {} (expected yyyy-MM-dd), so it's now permanent", super::normalize::quote(d)),
                                )),
                            }
                        }
                    }
                }
                _ => {}
            }
        }
        if !saw_users {
            ban.users.clear();
            if !ban.key.is_empty() {
                ban.key_may_name = true;
                ban.null_username = null_username;
            }
        }
        ban
    }
}

/// Adds the text of a scalar, or of each scalar in a list, leaving out blanks and "[]".
fn string_list<'a>(dst: &mut Vec<Cow<'a, str>>, node: Node<'a>) {
    let mut add = |v: Cow<'a, str>| {
        let v = trim_cow(v);
        if !v.is_empty() && v != "[]" {
            dst.push(v);
        }
    };
    match node {
        Node::Str(v) => add(v),
        Node::Seq(items) => items.into_iter().for_each(|i| {
            if let Node::Str(v) = i {
                add(v)
            }
        }),
        _ => {}
    }
}

pub fn trim_cow(s: Cow<'_, str>) -> Cow<'_, str> {
    match s {
        Cow::Borrowed(b) => Cow::Borrowed(b.trim()),
        Cow::Owned(o) if o.trim().len() == o.len() => Cow::Owned(o),
        Cow::Owned(o) => Cow::Owned(o.trim().to_owned()),
    }
}
