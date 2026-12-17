//! Reading ban files into a small tree of [`Node`]s, then into [`Raw`] bans.
//!
//! Block-style YAML, which is what TotalFreedomMod writes, goes through a fast line-based reader
//! that handles the simple subset those files use and gives up on anything else, which then goes
//! to saphyr, a complete YAML parser. JSON is cut into its top-level items, which serde_json reads
//! in parallel.

use std::borrow::Cow;

use saphyr_parser::{Event, Parser, ScalarStyle, StrInput};
use serde::de::{self, Deserialize, Deserializer, MapAccess, SeqAccess, Visitor};

use super::normalize::{is_ip, parse_expiry, trim, Expiry};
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

/// Reads block-style YAML of the shape ban files have, straight into r: a mapping of bans, each
/// a scalar, a list of scalars, or a mapping of fields whose values are scalars or lists of
/// scalars. It returns None, rather than guessing, for anything else, such as anchors, tags, flow
/// collections, block scalars, scalars that span lines, and deeper nesting.
pub fn fast_yaml<'a>(text: &'a str, first_line: usize, r: &mut Reader<'a>) -> Option<()> {
    let mut ls = Lines { text, pos: 0, line: first_line, peeked: None, cr: memchr::memchr(b'\r', text.as_bytes()).is_some() };
    while let Some(l) = ls.peek()? {
        if l.indent != 0 || is_seq_item(l.content) {
            return None;
        }
        let (k, rest) = key(l.content)?;
        ls.advance(l);
        let value = ls.value(rest, 0, r)?;
        let Some(k) = r.entry_key(k, l.number) else { continue };
        match value {
            Some(v) => r.list_entry(k, v),
            None => {
                // A mapping of fields.
                let indent = ls.peek()??.indent;
                r.det.map_entry = true;
                r.object_start(k);
                while let Some(f) = ls.peek()?.filter(|f| f.indent >= indent) {
                    if f.indent > indent || is_seq_item(f.content) {
                        return None;
                    }
                    let (name, rest) = key(f.content)?;
                    ls.advance(f);
                    let v = ls.value(rest, indent, r)??;
                    r.field(&name, v);
                }
                r.object_end();
            }
        }
    }
    Some(())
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

    /// Reads the value after "key:" at indent: Some(value), with a list's items in r.items, or
    /// None when a mapping follows on the next lines.
    fn value(&mut self, rest: &'a str, indent: usize, r: &mut Reader<'a>) -> Option<Option<Val<'a>>> {
        if let Some(node) = scalar(rest)? {
            // More lines would continue the scalar.
            return self.ends(indent, true)?.then(|| Some(r.val(node)));
        }
        match self.peek()? {
            Some(n) if is_seq_item(n.content) && n.indent >= indent => {
                self.seq(n.indent, n.indent == indent, r)?;
                Some(Some(Val::Seq))
            }
            Some(n) if n.indent > indent => Some(None),
            _ => Some(Some(Val::Null)),
        }
    }

    /// Reads a list of scalars at indent into r.items. compact is set for a list at the same
    /// indent as its key, which ends at the next key.
    fn seq(&mut self, indent: usize, compact: bool, r: &mut Reader<'a>) -> Option<()> {
        while let Some(l) = self.peek()? {
            if l.indent < indent || (compact && !is_seq_item(l.content)) {
                break;
            }
            if l.indent > indent || !is_seq_item(l.content) {
                return None;
            }
            self.advance(l);
            let item = scalar(&l.content[1..])?.unwrap_or(Node::Null);
            if !self.ends(indent, false)? {
                return None;
            }
            r.items.push(match item {
                Node::Str(s) => Some(s),
                _ => None,
            });
        }
        Some(())
    }

    /// Whether the value at indent ends here, rather than going on in deeper lines (or in a list
    /// at the same indent, for a key's value).
    fn ends(&mut self, indent: usize, key: bool) -> Option<bool> {
        Some(self.peek()?.is_none_or(|n| n.indent < indent || (n.indent == indent && !(key && is_seq_item(n.content)))))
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

fn next<'a>(p: &mut Parser<'a, StrInput<'a>>) -> Result<(Event<'a>, saphyr_parser::Span), String> {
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

/// Reads a JSON string, borrowing it from text when it has no escapes.
pub fn json_key(text: &str) -> Option<Cow<'_, str>> {
    serde_json::from_str::<JsonStr>(text).ok().map(|k| k.0)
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

/// Where a list of names, UUIDs, or IPs is in a pool: its start and length.
pub type Span = (u32, u32);

/// A ban as read from the file, before it's checked and cleaned up for Plex. Its lists are in
/// the pool of the Reader that read it.
#[derive(Default, Debug, PartialEq)]
pub struct Ban<'a> {
    pub key: Cow<'a, str>,
    pub users: Span,
    pub uuids: Span,
    pub ips: Span,
    pub reason: Cow<'a, str>,
    pub message: Cow<'a, str>,
    pub expiry: Option<Expiry>,
    pub warnings: Vec<Warning>,
    /// The ban has no username field, so its key might be the username.
    pub key_may_name: bool,
    pub null_username: bool,
}

#[derive(Debug, PartialEq)]
pub enum Raw<'a> {
    Ban(Ban<'a>),
    Skipped(Warning),
}

/// What the file looks like so far, to tell which format it is.
#[derive(Clone, Copy, Default, Debug, PartialEq)]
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

/// A value as bans use it. A list's items are in Reader::items: the text of each scalar, or
/// None for anything else.
pub enum Val<'a> {
    Null,
    Str(Cow<'a, str>),
    Seq,
    Other,
}

/// Turns what a parser reads into bans, noting what it sees in det. The fast YAML reader calls it
/// as it goes, and the others through the nodes they build.
#[derive(Default)]
pub struct Reader<'a> {
    pub det: Detector,
    pub out: Vec<Raw<'a>>,
    /// The bans' lists of names, UUIDs, and IPs.
    pub pool: Vec<Cow<'a, str>>,
    /// The items of the list being read.
    pub items: Vec<Option<Cow<'a, str>>>,
    /// The lists of the ban being read: names, UUIDs, and IPs.
    lists: [Vec<Cow<'a, str>>; 3],
    ban: Ban<'a>,
    saw_users: bool,
}

const USERS: usize = 0;
const UUIDS: usize = 1;
const IPS: usize = 2;

impl<'a> Reader<'a> {
    pub fn new(json: bool, size_hint: usize) -> Self {
        Reader { det: Detector { json, ..Detector::default() }, out: Vec::with_capacity(size_hint), ..Reader::default() }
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
            Node::Map(fields) => self.object(Cow::Borrowed(""), fields),
            _ => self.out.push(Raw::Skipped(Warning::new(format!("#{index}"), "skipped an item in the list that isn't a ban"))),
        }
    }

    /// Reads one entry of a top-level mapping.
    pub fn entry(&mut self, key: Cow<'a, str>, line: usize, value: Node<'a>) {
        let Some(key) = self.entry_key(key, line) else { return };
        match value {
            Node::Map(fields) => {
                self.det.map_entry = true;
                self.object(key, fields);
            }
            v => {
                let v = self.val(v);
                self.list_entry(key, v);
            }
        }
    }

    fn object(&mut self, key: Cow<'a, str>, fields: Vec<(Cow<'a, str>, usize, Node<'a>)>) {
        self.object_start(key);
        for (name, _, v) in fields {
            let v = self.val(v);
            self.field(&name, v);
        }
        self.object_end();
    }

    /// Turns a node into a value, putting a list's items in self.items.
    pub fn val(&mut self, n: Node<'a>) -> Val<'a> {
        match n {
            Node::Null => Val::Null,
            Node::Str(s) => Val::Str(s),
            Node::Seq(items) => {
                self.items.extend(items.into_iter().map(|i| match i {
                    Node::Str(s) => Some(s),
                    _ => None,
                }));
                Val::Seq
            }
            Node::Map(_) | Node::Other => Val::Other,
        }
    }

    /// The trimmed key of a top-level entry, or None if it's empty, which skips the entry.
    pub fn entry_key(&mut self, key: Cow<'a, str>, line: usize) -> Option<Cow<'a, str>> {
        let key = trim_cow(key);
        if key.is_empty() {
            self.out.push(Raw::Skipped(Warning::new(format!("line {line}"), "skipped entry with empty key")));
            self.items.clear();
            return None;
        }
        Some(key)
    }

    /// Reads an entry whose value isn't a mapping, like "name: [ips]" in permbans.yml.
    pub fn list_entry(&mut self, key: Cow<'a, str>, v: Val<'a>) {
        if let Val::Other = v {
            self.out.push(Raw::Skipped(Warning::new(key.into_owned(), "skipped entry with unsupported YAML structure")));
            return;
        }
        self.det.list_entry = true;
        self.ban.key = key.clone();
        self.lists[if is_ip(&key) { IPS } else { USERS }].push(key);
        self.add(IPS, v);
        self.saw_users = true;
        self.finish();
    }

    /// Starts reading a ban that's a mapping of fields.
    pub fn object_start(&mut self, key: Cow<'a, str>) {
        self.det.json_object |= self.det.json;
        self.ban.key = key;
        self.saw_users = false;
    }

    /// Reads a field of the ban being read.
    pub fn field(&mut self, name: &str, v: Val<'a>) {
        let mut buf = [0u8; 9];
        let name = trim(name);
        let lower = if name.len() <= 9 && name.is_ascii() {
            buf[..name.len()].copy_from_slice(name.as_bytes());
            buf[..name.len()].make_ascii_lowercase();
            std::str::from_utf8(&buf[..name.len()]).unwrap_or("")
        } else {
            "" // no field name is that long
        };
        match (lower, v) {
            ("username" | "user" | "name", Val::Null) => self.ban.null_username = true,
            ("username" | "user" | "name", Val::Str(u)) => {
                let u = trim_cow(u);
                if !u.is_empty() {
                    self.lists[USERS].push(u);
                    self.saw_users = true;
                }
            }
            ("users" | "usernames", v) => {
                self.det.plex_fields = true;
                self.saw_users = true;
                self.add(USERS, v);
            }
            ("uuid", Val::Str(u)) => {
                let u = trim_cow(u);
                if !u.is_empty() {
                    self.lists[UUIDS].push(u);
                }
            }
            ("uuid", v @ Val::Seq) => self.add(UUIDS, v),
            ("uuids", v) => {
                self.det.plex_fields = true;
                self.add(UUIDS, v);
            }
            ("ips" | "ip", v) => self.add(IPS, v),
            ("reason", Val::Str(r)) => self.ban.reason = trim_cow(r),
            ("message", v) => {
                self.det.plex_fields = true;
                if let Val::Str(m) = v {
                    self.ban.message = m;
                }
            }
            ("expiry" | "expires", v) => {
                self.det.expiry = true;
                if let Val::Str(d) = v {
                    let d = trim(&d);
                    if !d.is_empty() {
                        match parse_expiry(d) {
                            Some(e) => self.ban.expiry = Some(e),
                            None => {
                                let msg = format!("couldn't read expiry date {} (expected yyyy-MM-dd), so it's now permanent", super::normalize::quote(d));
                                self.ban.warnings.push(Warning::new(self.ban.key.to_string(), msg));
                            }
                        }
                    }
                }
            }
            _ => {}
        }
        self.items.clear();
    }

    /// Finishes the ban that's a mapping of fields.
    pub fn object_end(&mut self) {
        if !self.saw_users {
            self.lists[USERS].clear();
            if !self.ban.key.is_empty() {
                self.ban.key_may_name = true;
            }
        }
        if !self.ban.key_may_name {
            self.ban.null_username = false;
        }
        self.finish();
    }

    /// Moves the ban's lists into the pool, and the ban into out.
    fn finish(&mut self) {
        let mut ban = std::mem::take(&mut self.ban);
        for (i, span) in [&mut ban.users, &mut ban.uuids, &mut ban.ips].into_iter().enumerate() {
            *span = (self.pool.len() as u32, self.lists[i].len() as u32);
            self.pool.append(&mut self.lists[i]);
        }
        self.out.push(Raw::Ban(ban));
    }

    /// Adds the text of a scalar, or of each scalar in a list, leaving out blanks and "[]".
    fn add(&mut self, list: usize, v: Val<'a>) {
        let dst = &mut self.lists[list];
        let mut add = |v: Cow<'a, str>| {
            let v = trim_cow(v);
            if !v.is_empty() && v != "[]" {
                dst.push(v);
            }
        };
        match v {
            Val::Str(s) => add(s),
            Val::Seq => self.items.drain(..).flatten().for_each(add),
            _ => {}
        }
    }
}

pub fn trim_cow(s: Cow<'_, str>) -> Cow<'_, str> {
    match s {
        Cow::Borrowed(b) => Cow::Borrowed(trim(b)),
        Cow::Owned(o) if trim(&o).len() == o.len() => Cow::Owned(o),
        Cow::Owned(o) => Cow::Owned(trim(&o).to_owned()),
    }
}
