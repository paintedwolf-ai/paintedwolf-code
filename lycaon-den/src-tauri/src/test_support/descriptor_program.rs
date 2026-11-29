// The fixture uses its arguments and streams regardless of its executable name.
use std::io::{self, Read, Write};

fn main() -> io::Result<()> {
    let mut output = io::stdout().lock();
    if let Some(value) = std::env::args_os().nth(1) {
        writeln!(output, "{}", value.to_string_lossy())?;
        return output.flush();
    }

    let mut input = io::stdin().lock();
    let mut bytes = [0; 8192];
    loop {
        let length = input.read(&mut bytes)?;
        if length == 0 {
            return Ok(());
        }
        output.write_all(&bytes[..length])?;
        output.flush()?;
    }
}
