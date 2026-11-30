use nativegen::rendering::{RenderRequest, Renderer};
use std::path::Path;

fn run() -> Result<(), Box<dyn std::error::Error>> {
    let args: Vec<_> = std::env::args().collect();
    if !(3..=4).contains(&args.len()) {
        return Err(
            "Expected model directory, request JSON and optional signed artifact identity".into(),
        );
    }
    let file = std::fs::File::open(&args[2])?;
    if !file.metadata()?.is_file() || file.metadata()?.len() > 8 << 20 {
        return Err("Request exceeds its bounds".into());
    }
    let request: RenderRequest = serde_json::from_reader(file)?;
    let directory = Path::new(&args[1]);
    let renderer = match args.get(3) {
        Some(identity) => Renderer::load_for_artifact(directory, identity)?,
        None => Renderer::load(directory)?,
    };
    let rendered = renderer.render(&request, 65536)?;
    println!("{}", serde_json::to_string(&rendered)?);
    Ok(())
}

fn main() {
    if let Err(error) = run() {
        eprintln!("nativegen render: {error}");
        std::process::exit(1);
    }
}
