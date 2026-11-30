# tmux-remote

อ่านและพิมพ์ลง tmux session บนเครื่องนี้จาก Telegram เพื่อตามงานที่รันอยู่ใน Claude Code จากโทรศัพท์ โดยไม่ต้องเปิด SSH หรือ tmux บนโทรศัพท์

บริการนี้เป็น Go ตัวเดียว ไม่มี dependency ภายนอก และใช้ได้กับโปรแกรมใดก็ตามที่รันอยู่ใน pane

## คำสั่ง

| คำสั่ง | ทำอะไร |
|---|---|
| `/ls` | แสดง session, โปรแกรมที่รันอยู่ และโฟลเดอร์ |
| `/tail <session> [บรรทัด 1-300]` | อ่านจอของ session นั้น (ค่าเริ่มต้น 80) |
| `/watch <session>` | ดูจอของ session นั้นแบบอัปเดตต่อเนื่อง |
| `/stop` | หยุดดู |
| `/say <session> <ข้อความ>` | พิมพ์ข้อความแล้วกด Enter |
| `/unlock <รหัส 6 หลัก>` | อนุญาตให้ `/say` พิมพ์ลง terminal ได้ตามจำนวนนาทีที่ตั้ง |
| `/lock` | ล็อกกลับทันที |

`/say` รับข้อความบรรทัดเดียว ถ้ามีขึ้นบรรทัดใหม่ระบบจะรวมเป็นช่องว่าง

`/watch` ส่งข้อความเดียวแล้วแก้เนื้อหาในข้อความเดิมทุก 2 วินาทีเมื่อจอเปลี่ยน Telegram ไม่มีการ stream สำหรับบอท จอจึงมาถึงช้ากว่าจริงราว 2 วินาที เป็นข้อความธรรมดาไม่มีสี และเห็นได้ครั้งละ session เดียว การดูหยุดเองเมื่อจอนิ่ง 60 วินาทีหรือครบ 10 นาที และข้อความจะเปลี่ยนหัวเป็น "หยุดดู" เมื่อจบ

## ความปลอดภัย

- **`/say` คือการพิมพ์บนคีย์บอร์ดของเครื่องนี้:** ใครคุมบัญชี Telegram ที่อยู่ใน allow-list ได้ คนนั้นสั่ง Claude Code ได้
- **ด่านแรกคือ chat ID:** บริการตอบเฉพาะ chat ใน `TELEGRAM_ALLOWED_CHAT_IDS`
- **terminal เปล่าต้องปลดล็อกก่อน:** `/say` พิมพ์ลงโปรแกรมที่อยู่ใน `SAY_AGENT_PROGRAMS` ได้เลย ส่วน pane อื่นต้องผ่าน `/unlock` ด้วยรหัสจาก authenticator app บนโทรศัพท์ รหัสเปลี่ยนทุก 30 วินาที และพิมพ์ผิด 5 ครั้งจะล็อก 10 นาที
- **ข้อความผ่านเซิร์ฟเวอร์ Telegram:** ทั้งคำสั่งและเนื้อหาจอที่ `/tail` ส่งกลับไม่ได้เข้ารหัสแบบ end-to-end
- **ทุกครั้งที่มี `/say` ถูกบันทึกลง journal:** ด้วย `journalctl --user -u tmux-remote`

ถ้าบัญชี Telegram ถูกแฮก ให้ตัด session ของคนรุกรานที่ Settings > Devices แล้วหยุดบริการด้วย `systemctl --user stop tmux-remote`

## ติดตั้ง

1. สร้าง bot ใหม่กับ @BotFather การใช้ bot ที่มีโปรแกรมอื่นอ่านข้อความอยู่แล้วจะทำให้ทั้งสองชนกัน
2. คัดลอก `.env.example` ไปเป็น `~/.config/tmux-remote/.env` แล้วใส่ token ที่ได้
3. เพิ่ม `TOTP_SECRET` ลง authenticator app ด้วยคำสั่งที่เขียนไว้ใน `.env.example`
4. ติดตั้งและเปิดบริการ

```bash
go build -o ~/.local/bin/tmux-remote .
cp tmux-remote.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now tmux-remote
```

5. ถ้ายังไม่รู้ chat ID ของตัวเอง ให้เว้น `TELEGRAM_ALLOWED_CHAT_IDS` ว่างไว้ก่อน ส่ง `/whoami` แล้วนำค่าที่ได้ไปใส่ จากนั้น `systemctl --user restart tmux-remote`

## ทดสอบ

```bash
go test ./...
```
