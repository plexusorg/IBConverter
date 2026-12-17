//! Reading a ban file a batch at a time, so a huge file needs little more memory than a small one.
//! Each batch ends at a top-level key (YAML) or item (JSON), so its parts can be read in parallel.

use std::io::{self, Read, SeekFrom};
use std::ops::Range;

use rayon::prelude::*;

use super::{Error, Source};

/// About how much of the file is read at a time. Bigger is a little faster, and smaller uses less
/// memory.
const BATCH: usize = 1 << 20;

/// A piece of the file, cut into parts that can each be read on their own.
pub struct Batch {
    text: String,
    first_line: usize,
    json: bool,
    /// The parts' ends. Each starts where the last ended.
    ends: Vec<usize>,
    /// The JSON items of each part.
    items: Vec<Vec<JsonItem>>,
}

/// A part of a batch, checked and ready to read.
pub struct Part<'a> {
    pub text: &'a str,
    pub first_line: usize,
    pub json: bool,
    /// For JSON, its items, with ranges in text.
    pub items: Vec<JsonItem>,
}

#[derive(Clone)]
pub struct JsonItem {
    /// The key's string, quotes included, for an object.
    pub key: Option<Range<usize>>,
    pub value: Range<usize>,
    /// Its position in an array, counting from 1.
    pub index: usize,
}

impl Batch {
    /// The batch's parts, which it checks in parallel: that YAML can be read a part at a time,
    /// and which line each starts on.
    pub fn parts(&self) -> Result<Vec<Part<'_>>, Error> {
        let starts = std::iter::once(0).chain(self.ends.iter().copied());
        let checked: Vec<(&str, usize)> = starts
            .zip(&self.ends)
            .collect::<Vec<_>>()
            .into_par_iter()
            .map(|(start, &end)| {
                let b = &self.text.as_bytes()[start..end];
                // Lines at the top level that aren't keys mean YAML this can't cut up, like a list
                // or a second document.
                let special = |c: Option<&u8>| matches!(c, Some(b'-' | b'.' | b'%' | b'?' | b'{' | b'}' | b'[' | b']' | b'&' | b'*' | b'!' | b'|' | b'>'));
                if !self.json && special(b.first()) {
                    return Err(Error::Restart);
                }
                let mut lines = 0;
                for nl in memchr::memchr_iter(b'\n', b) {
                    lines += 1;
                    if !self.json && special(b.get(nl + 1)) {
                        return Err(Error::Restart);
                    }
                }
                Ok((&self.text[start..end], lines))
            })
            .collect::<Result<_, _>>()?;
        let mut line = self.first_line;
        let mut start = 0;
        Ok(checked
            .into_iter()
            .zip(&self.ends)
            .enumerate()
            .map(|(i, ((text, lines), &end))| {
                let items = self.items.get(i).map_or(Vec::new(), |items| {
                    let shift = |r: &Range<usize>| r.start - start..r.end - start;
                    items.iter().map(|it| JsonItem { key: it.key.as_ref().map(shift), value: shift(&it.value), index: it.index }).collect()
                });
                let part = Part { text, first_line: line, json: self.json, items };
                (line, start) = (line + lines, end);
                part
            })
            .collect())
    }
}

#[derive(Clone, Copy, PartialEq)]
enum State {
    Open,
    First,
    Next,
    AfterItem,
    Closed,
}

#[derive(Clone, Copy)]
pub struct Json {
    pub array: bool,
    state: State,
    index: usize,
}

pub struct Input<'s> {
    src: &'s mut dyn Source,
    buf: Vec<u8>,
    eof: bool,
    /// The line buf starts on.
    line: usize,
    /// Set for JSON, None for YAML.
    pub json: Option<Json>,
}

impl<'s> Input<'s> {
    /// Starts reading src, skipping a byte order mark, and tells JSON from YAML by the first
    /// character.
    pub fn new(src: &'s mut dyn Source) -> Result<Self, Error> {
        let mut input = Input { src, buf: Vec::new(), eof: false, line: 1, json: None };
        input.fill(BATCH)?;
        if input.buf.starts_with(b"\xEF\xBB\xBF") {
            input.buf.drain(..3);
        }
        while !input.eof && input.buf.iter().all(u8::is_ascii_whitespace) {
            input.fill(input.buf.len() * 2)?;
        }
        if matches!(input.buf.iter().find(|c| !c.is_ascii_whitespace()), Some(b'{' | b'[')) {
            input.json = Some(Json { array: false, state: State::Open, index: 0 });
        }
        Ok(input)
    }

    /// Reads until buf has want bytes or the file ends.
    fn fill(&mut self, want: usize) -> io::Result<()> {
        if !self.eof && self.buf.len() < want {
            let need = want - self.buf.len();
            let n = (&mut *self.src).take(need as u64).read_to_end(&mut self.buf)?;
            self.eof = n < need;
        }
        Ok(())
    }

    /// The next batch, cut into about n parts, or None at the end of the file.
    pub fn next_batch(&mut self, n: usize) -> Result<Option<Batch>, Error> {
        self.fill(BATCH)?;
        let (end, items) = loop {
            let found = match &mut self.json {
                None => yaml_cut(&self.buf, self.eof).map(|end| (end, Vec::new())),
                Some(j) => {
                    let mut scan = *j;
                    let res = json_items(&self.buf, &mut scan, self.eof)?;
                    if res.is_some() {
                        *j = scan;
                    }
                    res
                }
            };
            match found {
                Some(found) => break found,
                // One entry is bigger than the buffer, so read more.
                None if !self.eof => self.fill(self.buf.len() * 2)?,
                None => break (self.buf.len(), Vec::new()),
            }
        };
        if end == 0 && self.eof {
            return Ok(None);
        }
        let rest = self.buf.split_off(end);
        let mut bytes = std::mem::replace(&mut self.buf, rest);
        let mut ends = if self.json.is_some() { json_ends(&items, end, n) } else { yaml_ends(&bytes, n) };
        // Check it's UTF-8 in parallel, a part at a time, since parts start at a line or an item.
        let ranges: Vec<Range<usize>> = std::iter::once(0).chain(ends.iter().copied()).zip(ends.iter().copied()).map(|(a, b)| a..b).collect();
        if !ranges.into_par_iter().all(|r| std::str::from_utf8(&bytes[r]).is_ok()) {
            if self.json.is_some() {
                return Err(Error::Restart);
            }
            bytes = String::from_utf8_lossy(&bytes).into_owned().into_bytes();
            ends = yaml_ends(&bytes, n);
        }
        // SAFETY: every part is valid UTF-8, and they're cut between characters.
        let text = unsafe { String::from_utf8_unchecked(bytes) };
        let batch = Batch { first_line: self.line, json: self.json.is_some(), ends, items: split_items(items, n), text };
        self.line += memchr::memchr_iter(b'\n', batch.text.as_bytes()).count();
        Ok(Some(batch))
    }

    /// Whether any ban after what's been read so far has a field only Plex files have. A quick
    /// look through the text usually rules that out, and otherwise the rest is read to find out.
    /// Afterwards, reading carries on where it was.
    pub fn plex_fields_ahead(&mut self, parse: impl Fn(&Batch) -> Result<bool, Error>) -> Result<bool, Error> {
        let pos = self.src.stream_position()?;
        let mut maybe = might_have_plex_fields(&self.buf);
        // The end of what was looked at, in case a field's name is cut in two.
        let mut window = self.buf[self.buf.len().saturating_sub(32)..].to_vec();
        while !maybe && !self.eof {
            let keep = window.len();
            let n = (&mut *self.src).take(BATCH as u64).read_to_end(&mut window)?;
            if n == 0 {
                break;
            }
            maybe = might_have_plex_fields(&window);
            window.drain(..window.len() - 32.min(keep + n));
        }
        let found = if maybe {
            self.src.seek(SeekFrom::Start(pos))?;
            let mut ahead = Input { src: &mut *self.src, buf: self.buf.clone(), eof: self.eof, line: self.line, json: self.json };
            let mut found = false;
            while let Some(b) = ahead.next_batch(rayon::current_num_threads() * 4)? {
                if parse(&b)? {
                    found = true;
                    break;
                }
            }
            found
        } else {
            false
        };
        self.src.seek(SeekFrom::Start(pos))?;
        Ok(found)
    }
}

/// Where the parts of a batch of YAML end: at the first top-level key after about each nth of
/// it.
fn yaml_ends(b: &[u8], n: usize) -> Vec<usize> {
    let (end, size) = (b.len(), (b.len() / n).max(16 << 10));
    let mut ends = Vec::new();
    let mut at = size;
    while at < end {
        match memchr::memchr_iter(b'\n', &b[at..]).map(|i| at + i + 1).find(|&i| i < end && !matches!(b[i], b' ' | b'\t' | b'#' | b'\r' | b'\n')) {
            Some(cut) => {
                ends.push(cut);
                at = cut + size;
            }
            None => break,
        }
    }
    ends.push(end);
    ends
}

/// Where the parts of a batch of JSON end: after about each nth of its items.
fn json_ends(items: &[JsonItem], end: usize, n: usize) -> Vec<usize> {
    let mut ends: Vec<usize> = items.chunks(items.len().div_ceil(n).max(1)).map(|c| c[c.len() - 1].value.end).collect();
    ends.pop();
    ends.push(end);
    ends
}

fn split_items(items: Vec<JsonItem>, n: usize) -> Vec<Vec<JsonItem>> {
    items.chunks(items.len().div_ceil(n).max(1)).map(<[JsonItem]>::to_vec).collect()
}

/// Finds where to end a batch of YAML: at the start of the last top-level key in buf, or at the
/// end of the file. It returns None if there isn't one.
fn yaml_cut(buf: &[u8], eof: bool) -> Option<usize> {
    if eof {
        return Some(buf.len());
    }
    memchr::memrchr_iter(b'\n', buf).map(|i| i + 1).find(|&i| i < buf.len() && !matches!(buf[i], b' ' | b'\t' | b'#' | b'\r' | b'\n'))
}

/// Reads as many whole top-level items of a JSON object or array from b as there are, returning
/// where they end (or None if there are none yet) and the items. It returns Restart if b isn't
/// JSON.
fn json_items(b: &[u8], j: &mut Json, eof: bool) -> Result<Option<(usize, Vec<JsonItem>)>, Error> {
    let ws = |mut i: usize| {
        while i < b.len() && matches!(b[i], b' ' | b'\t' | b'\n' | b'\r') {
            i += 1;
        }
        i
    };
    // Where the value starting at i ends: Some(end), or None if b ends first. It only finds the
    // end; serde_json checks the rest later.
    let value_end = |i: usize| -> Result<Option<usize>, Error> {
        let (open, close) = match b[i] {
            b'"' => return Ok(string_end(b, i)),
            b'{' => (b'{', b'}'),
            b'[' => (b'[', b']'),
            _ => {
                return match b[i..].iter().position(|c| matches!(c, b',' | b'}' | b']' | b' ' | b'\t' | b'\n' | b'\r')) {
                    Some(0) => Err(Error::Restart),
                    Some(n) => Ok(Some(i + n)),
                    // A number or word that reaches the end of the file is whole.
                    None => Ok(eof.then_some(b.len())),
                };
            }
        };
        // Inside an object only braces count, and inside an array only brackets, outside strings.
        let (mut depth, mut j) = (0usize, i);
        loop {
            let Some(k) = memchr::memchr3(b'"', open, close, &b[j..]) else { return Ok(None) };
            j += k;
            if b[j] == b'"' {
                let Some(end) = string_end(b, j) else { return Ok(None) };
                j = end;
                continue;
            }
            if b[j] == open {
                depth += 1;
            } else {
                depth -= 1;
                if depth == 0 {
                    return Ok(Some(j + 1));
                }
            }
            j += 1;
        }
    };
    let close = |j: &Json| if j.array { b']' } else { b'}' };
    let (mut items, mut done, mut i) = (Vec::new(), 0, 0);
    loop {
        i = ws(i);
        if i >= b.len() {
            break;
        }
        match j.state {
            State::Open => {
                j.array = match b[i] {
                    b'[' => true,
                    b'{' => false,
                    _ => return Err(Error::Restart),
                };
                (j.state, i) = (State::First, i + 1);
                done = i;
            }
            State::First if b[i] == close(j) => {
                (j.state, i) = (State::Closed, i + 1);
                done = i;
            }
            State::First | State::Next => {
                let mut key = None;
                if !j.array {
                    if b[i] != b'"' {
                        return Err(Error::Restart);
                    }
                    let Some(end) = string_end(b, i) else { break };
                    key = Some(i..end);
                    i = ws(end);
                    match b.get(i) {
                        Some(b':') => i = ws(i + 1),
                        Some(_) => return Err(Error::Restart),
                        None => break,
                    }
                    if i >= b.len() {
                        break;
                    }
                }
                let Some(end) = value_end(i)? else { break };
                j.index += 1;
                items.push(JsonItem { key, value: i..end, index: j.index });
                (j.state, i) = (State::AfterItem, end);
                done = i;
            }
            State::AfterItem => {
                if b[i] == b',' {
                    j.state = State::Next;
                } else if b[i] == close(j) {
                    j.state = State::Closed;
                } else {
                    return Err(Error::Restart);
                }
                i += 1;
                done = i;
            }
            State::Closed => return Err(Error::Restart), // something after the end
        }
    }
    if eof {
        if j.state != State::Closed || ws(done) != b.len() {
            return Err(Error::Restart);
        }
        return Ok(Some((b.len(), items)));
    }
    Ok((done > 0).then_some((done, items)))
}

/// The end of the JSON string starting at i, or None if b ends first.
fn string_end(b: &[u8], mut i: usize) -> Option<usize> {
    loop {
        i += 1 + memchr::memchr2(b'"', b'\\', b.get(i + 1..)?)?;
        if b[i] == b'"' {
            return Some(i + 1);
        }
        i += 1;
    }
}

/// Whether text might have a field only Plex files have (users, usernames, uuids, or message)
/// as a key. When it says no, there are none. It looks at pieces of text in parallel.
fn might_have_plex_fields(text: &[u8]) -> bool {
    use rayon::prelude::*;
    let pieces: Vec<usize> = (0..text.len()).step_by(256 << 10).collect();
    pieces.into_par_iter().any(|start| {
        let end = (start + (256 << 10)).min(text.len());
        // Every name has an s in it, so look around each s.
        let words: [(&[u8], usize); 5] = [(b"users", 1), (b"usernames", 1), (b"uuids", 4), (b"message", 2), (b"message", 3)];
        let key_like = |mut i: usize| {
            if matches!(text.get(i), Some(b'"' | b'\'')) {
                i += 1;
            }
            while matches!(text.get(i), Some(b' ' | b'\t')) {
                i += 1;
            }
            matches!(text.get(i), None | Some(b':' | b'\n' | b'\r'))
        };
        memchr::memchr3_iter(b's', b'S', b'\\', &text[start..end]).any(|i| {
            let i = start + i;
            if text[i] == b'\\' {
                // An escape that could spell out a name.
                return matches!(text.get(i + 1), Some(b'x' | b'u' | b'U'));
            }
            words.iter().any(|&(w, at)| i >= at && text.get(i - at..i - at + w.len()).is_some_and(|t| t.eq_ignore_ascii_case(w)) && key_like(i - at + w.len()))
        }) || memchr::memchr_iter(b'?', &text[start..end]).any(|i| {
            // "? " starts a key that can span lines.
            let i = start + i;
            matches!(text.get(i + 1), None | Some(b' ' | b'\t' | b'\n' | b'\r')) && text[..i].iter().rev().take_while(|&&c| c != b'\n').all(|&c| c == b' ')
        })
    })
}
