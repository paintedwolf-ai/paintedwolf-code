"""Build documents, then reopen the serialized bytes in the installed Python engine."""

FORMATS = {
    "pdf": """
from fpdf import FPDF
from pypdf import PdfReader
doc = FPDF()
doc.add_page()
doc.set_font("Helvetica", size=12)
doc.cell(text=token)
buf.write(bytes(doc.output()))
buf.seek(0)
observed = PdfReader(buf).pages[0].extract_text().strip()
""",
    "docx": """
from docx import Document
doc = Document()
doc.add_paragraph(token)
doc.save(buf)
buf.seek(0)
observed = Document(buf).paragraphs[0].text
""",
    "xlsx": """
from openpyxl import Workbook, load_workbook
doc = Workbook()
doc.active["A1"] = token
doc.save(buf)
buf.seek(0)
observed = load_workbook(buf).active["A1"].value
""",
    "pptx": """
from pptx import Presentation
doc = Presentation()
slide = doc.slides.add_slide(doc.slide_layouts[5])
slide.shapes.title.text = token
doc.save(buf)
buf.seek(0)
observed = Presentation(buf).slides[0].shapes.title.text
""",
    "html": """
from html.parser import HTMLParser
class Text(HTMLParser):
    def handle_data(self, data):
        self.value = data
buf.write(("<p>" + token + "</p>").encode())
parser = Text()
parser.feed(buf.getvalue().decode())
observed = parser.value
""",
    "markdown": """
buf.write(("# " + token + "\\n").encode())
buf.seek(0)
from markdown_it import MarkdownIt
tokens = MarkdownIt().parse(buf.read().decode())
assert tokens[0].tag == "h1"
observed = tokens[1].content
""",
}


def document_script(name, token):
    return ("from io import BytesIO\nbuf = BytesIO()\ntoken = " + repr(token)
            + "\n" + FORMATS[name] + "\nassert observed == token\nprint(observed)")
