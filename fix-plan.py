import re

with open("PLAN.md", "r", encoding="utf-8") as f:
    text = f.read()

# Чиним склеившийся перенос строки из прошлого прогона, если он есть
text = text.replace("11434general_settings:", "11434\n\n  general_settings:")

# 1. Склеиваем URL (только горизонтальные пробелы [ \t]*, без захвата \n)
url_pattern = re.compile(
    r'\b(https?)[ \t]*:[ \t]*//[ \t]*([a-zA-Z0-9_<>.-]+(?:[ \t]*\.[ \t]*[a-zA-Z0-9_<>.-]+)*)(?:[ \t]*:[ \t]*(\d+))?((?:[ \t]*/[ \t]*[a-zA-Z0-9_.-]+)*(?:[ \t]*/)?)'
)

def fix_url(m):
    proto = m.group(1)
    host = re.sub(r'[ \t]+', '', m.group(2))
    port = f":{m.group(3)}" if m.group(3) else ""
    path = re.sub(r'[ \t]+', '', m.group(4))
    return f"{proto}://{host}{port}{path}"

text = url_pattern.sub(fix_url, text)

# 2. Склеиваем Go-пакеты и Docker-образы без протокола
pkg_pattern = re.compile(
    r'\b([a-zA-Z0-9_-]+(?:[ \t]*\.[ \t]*[a-zA-Z0-9_-]+)+(?:[ \t]*:[ \t]*[a-zA-Z0-9_.-]+)?(?:[ \t]*/[ \t]*[a-zA-Z0-9_.-]+)+)'
)
text = pkg_pattern.sub(lambda m: re.sub(r'[ \t]+', '', m.group(1)), text)

with open("PLAN.md", "w", encoding="utf-8") as f:
    f.write(text)

print("PLAN.md аккуратно очищен.")