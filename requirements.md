This is a web application providing a functionality of a simple song queue.

Technology: golang + daisy.io + htmlx + javascript

Features:
- Create a project directory
- Upload songs - saves on google cloud storage. Accept only mp3 files.
  - Aloows to edit its display name
- Order songs in queue (draggable)
- Configure each songs:
    - Start time (drag bar)
    - End time (drag bar)
    - Ease in
    - Ease out
    - raise/lower volume
- Project configuration
    - Auto play next song.
    - Duplicate song - a pop up menu clicking on a song in a queue. Should just create a reference to a file.
- Controls
  - Clicking on a song starts/stops it with an indication when it is playing.
  - 
- Other
   - Cache songs on client side for 1 week.
   - Each project must be accepsible via direct url
   - No user registration or accounts needs
   - Users and password are specified via env vars in a format `USER:PASSWORD,USER:PASSWORD`
   - Users must login via basic auth.