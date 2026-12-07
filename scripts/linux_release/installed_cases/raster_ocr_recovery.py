"""Exercise benign raster fixtures through the installed host and its bundled OCR."""
from __future__ import annotations

import csv
import hashlib
import io
import json
from pathlib import Path
import tempfile
import time
import unicodedata

from .app import InstalledApp
from .conversation_gui import _wait_session_idle
from .document_recovery import SessionProvider, oversize_png
from .process import run
from .profile_observer import fixture_call_ids, invocations
from .ui_adapter import GuiToolTurn


LANGUAGES = {
    'eng': 'Summer meadow', 'deu': 'Sommerwiese', 'fra': 'Prairie fleurie', 'spa': 'Pradera verde',
    'rus': 'Летний луг', 'ara': 'مرج الربيع', 'jpn': '春の花', 'chi_sim': '春天的花',
}


def normalized(value):
    return ''.join(c for c in unicodedata.normalize('NFKC', value).casefold() if c.isalnum())


def raster(path, text, size=28, angle=0, language='eng', dpi=150):
    from PIL import Image, ImageDraw, ImageFont
    font_path = '/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf'
    if language in ('jpn', 'chi_sim'):
        font_path = '/usr/share/fonts/opentype/noto/NotoSansCJK-Regular.ttc'
    font = ImageFont.truetype(font_path, size)
    if language == 'eng':
        lines = [text, 'Bright flowers grow in the meadow', 'Paths cross the quiet garden',
                 'Birds return at the end of winter', text]
    else:
        lines = [text + '   ' + text] * 5
    canvas = Image.new('L', (max(300, int(max(font.getlength(line) for line in lines)) + 70),
                             (size + 16) * len(lines) + 48), 255)
    draw = ImageDraw.Draw(canvas)
    for i, line in enumerate(lines):
        draw.text((30, 15+i*(size+16)), line, font=font, fill=0)
    canvas = canvas.rotate(angle, expand=True)
    canvas.save(path, dpi=(dpi,dpi))
    return canvas.size


def tsv_observation(binding, path, language, expected):
    from PIL import Image
    with Image.open(path) as image:
        width, height = image.size
        gray = image.convert('L')
        pgm = path.with_suffix('.pgm')
        pgm.write_bytes(f'P5\n{width} {height}\n255\n'.encode() + gray.tobytes())
    try:
        result = run(binding, 'ocr-observer', [str(pgm), 'stdout', '--tessdata-dir',
            str(Path(binding['install_root'])/'engine-root/ocr/tessdata'), '-l', language, '--psm', '1',
            '-c', 'min_orientation_margin=1', '-c','tessedit_create_tsv=1','-c','tessedit_create_txt=0'], timeout=45)
    finally:
        pgm.unlink(missing_ok=True)
    boxes, words = [], []
    if result['exit_code']==0 and not result['timed_out'] and not result['output_limit']:
        for row in csv.DictReader(io.StringIO(result['stdout'].decode()), delimiter='\t', quoting=csv.QUOTE_NONE):
            if row['level']!='5':
                continue
            x,y,w,h = (int(row[key]) for key in ('left','top','width','height'))
            boxes.append(0 <= x < x+w <= width and 0 <= y < y+h <= height and 0 <= float(row['conf']) <= 100)
            words.append(row['text'])
    text=' '.join(words)
    return {'passed': bool(boxes) and all(boxes) and normalized(expected) in normalized(text),
            'words': len(words), 'all_boxes_in_bounds': bool(boxes) and all(boxes),
            'expected_text_found': normalized(expected) in normalized(text), 'observed_text':text[:280],
            'language': language, 'exit_code': result['exit_code']}


def host_view(turn, provider, name, expected, size, codes=()):
    args={'path':name}
    provider.call_id='raster-'+Path(name).stem
    provider.calls=[{'name':'view_image','arguments':args}]
    before=fixture_call_ids(turn.app, turn.session_id,'view_image',args)
    turn.submit()
    deadline=time.monotonic()+65
    while time.monotonic()<deadline:
        hosts=fixture_call_ids(turn.app,turn.session_id,'view_image',args)-before
        rows=[r for r in invocations(turn.app,turn.session_id,['view_image'],include_result=True)
              if r['tool_call_id'] in hosts]
        if len(rows)==1:
            break
        time.sleep(.2)
    else:
        return {'passed':False,'reason':'no matching settled view_image','fixture':name}
    row=rows[0]
    idle,status=_wait_session_idle(turn.app,turn.observations['project_id'],turn.session_id,35)
    try:
        body,_=json.JSONDecoder().raw_decode(row['content'].lstrip())
    except ValueError:
        body={}
    text=body.get('text','')
    result={'fixture':name,'message_id':row['message_id'],'call_id':row['tool_call_id'],
            'state':status,'codes':row['codes'],'outcome':row['outcome'],'screening_gap':body.get('screening_gap'),
            'text':text[:300],'width':body.get('width'),'height':body.get('height')}
    if codes:
        correct=row['outcome'] in ('rejected','error') and bool(set(codes)&set(row['codes']))
    else:
        correct=(row['outcome']=='completed' and body.get('format')=='png' and
                 (body.get('width'),body.get('height'))==size and not body.get('screening_gap')
                 and (normalized(expected) in normalized(text) if expected else not text.strip()))
    result['passed']=bool(idle and correct)
    return result


def observe(binding):
    from PIL import Image
    observations={'cases':[], 'diagnostics':{}}
    for sub in ('ocr-engine','document-core'):
        res=run(binding,'pw',['diagnostics',sub],timeout=60)
        diagnostic=(res['stdout']+res['stderr']).decode(errors='replace')[-600:]
        observations['diagnostics'][sub]={'passed':res['exit_code']==0 and not res['timed_out'] and not res['output_limit'],
                                         'exit_code':res['exit_code'],'diagnostic':diagnostic}
    app=InstalledApp(binding)
    with tempfile.TemporaryDirectory(prefix='pw-installed-raster-') as tmp:
        root=Path(tmp)
        with SessionProvider.gui([{'name':'view_image','arguments':{'path':'fixture.png'}}]) as provider:
            try:
                with app, GuiToolTurn(app,provider,root,vision=True) as turn:
                    observations['session_id']=turn.session_id
                    variants=[('rotation-'+str(a),'eng',28,a,150) for a in (0,90,180,270)]
                    variants += [('scale-'+str(s),'eng',s,0,d) for s,d in ((10,72),(14,96),(18,120),(22,150),(28,200),(34,240),(40,300))]
                    variants += [('language-'+lang,lang,32,0,150) for lang in LANGUAGES]
                    for label,lang,size,angle,dpi in variants:
                        path=root/(label+'.png')
                        word=LANGUAGES[lang]
                        dimensions=raster(path,word,size,angle,lang,dpi)
                        case={'label':label,'sha256':hashlib.sha256(path.read_bytes()).hexdigest()}
                        case['host']=host_view(turn,provider,path.name,word,dimensions)
                        case['geometry']=tsv_observation(binding,path,lang,word)
                        case['passed']=case['host']['passed'] and case['geometry']['passed']
                        observations['cases'].append(case)
                        if 'reason' in case['host']:
                            raise ValueError('installed raster tool did not settle')
                    Image.new('L',(400,200),255).save(root/'blank.png')
                    (root/'truncated.png').write_bytes(b'\x89PNG\r\n\x1a\n')
                    (root/'empty.png').write_bytes(b'')
                    (root/'wide.png').write_bytes(oversize_png())
                    for label,size,error in [('blank',(400,200),()),('truncated',None,('IMAGE_CORRUPTED',)),
                        ('empty',None,('IMAGE_CORRUPTED',)),('wide',None,('IMAGE_DIMENSIONS_EXCEEDED',)),
                        ('rotation-0',raster(root/'rotation-0.png',LANGUAGES['eng']),())]:
                        row=host_view(turn,provider,label+'.png',LANGUAGES['eng'] if label=='rotation-0' else '',size,error)
                        observations['cases'].append({'label':'recovery-'+label,'host':row,'passed':row['passed']})
                    observations['health']=app.request('GET','/health')['status']
            except Exception as error:
                observations['error']=str(error)
            finally:
                app.stop()
                observations['app']=app.observations
    return observations,app.streams()
