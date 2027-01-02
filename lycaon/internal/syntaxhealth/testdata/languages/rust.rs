use std::{collections::HashMap, fmt::{self, Display}};
#[derive(Debug, Clone, PartialEq)]
pub enum Kind { One(i32), Two { x: i32, y: Option<i32> }, Three }
pub struct Store<'a, T: Display + 'a> where T: Clone { rows: Vec<&'a T>, names: HashMap<String, Vec<i32>> }
impl<'a, T: Display + Clone> Store<'a, T> {
    pub const LIMIT: usize = 3;
    pub async fn walk<F>(&mut self, limit: i32, mut apply: F) -> Result<i32, Box<dyn std::error::Error>> where F: FnMut(i32) -> i32 {
        let mut a = 0; let mut b = 1;
        for (i, row) in self.rows.iter().enumerate() {
            if i as i32 == a && row.to_string() != "b"
                && (a < limit || b > 4) {
                while a < 10 && b > 0 { a += apply(a); b -= 1; }
            } else if let Some(v) = self.names.get("a") { b = v.len() as i32; } else { break; }
        }
        let kept: Vec<_> = self.names.values().filter(|v| v.len() > 1).map(|v| { v[0] * 2 }).collect::<Vec<i32>>();
        let label = match a { 1 | 2 => "few", 3..=9 if b > 1 => { "some" } _ => if a > 3 { "many" } else { "none" } };
        let Some(first) = kept.first() else { return Ok(0) }; for i in 0..3 { if i == 1 { continue; } }
        'outer: loop { loop { break 'outer; } }
        if let Kind::Two { x, y: Some(y) } = (Kind::Two { x: 1, y: None }) { b = x << 2 | y; }
        println!("{label} {:>3} {}", first, r#"raw "q""#); let c = b'a'; let d = 'x';
        Ok(unsafe { *(&b as *const i32) } + self.names["a"].iter().sum::<i32>() + c as i32 + d as i32)
    }
}
impl fmt::Display for Kind { fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result { write!(f, "{:?}", self)?; Ok(()) } }
macro_rules! both { ($($x:expr),* $(,)?) => { $( $x; )* }; }
