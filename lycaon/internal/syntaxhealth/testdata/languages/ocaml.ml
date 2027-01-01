module Orders = struct
  type kind = One of int | Two of { x : int; y : float } | Three
  type 'a store = { rows : 'a list; mutable total : int }
  exception Empty of string
  let limits = [ ("low", 1); ("high", 9) ]
  let rec walk ?(limit = 3) ~keep store =
    let a = ref 0 and b = ref 1 in
    List.iter (fun row ->
      if keep row && !a <> !b
         && (!a < limit || !b > 4) then begin
        while !a < 10 && !b > 0 do a := !a + 2; decr b done
      end else if !a = 3 then b := 0 else ()) store.rows;
    for i = 0 to 3 do store.total <- store.total + i done;
    match store.rows, !a with
    | [], _ -> raise (Empty "no")
    | x :: _, n when n > 3 -> (try Some x with Not_found -> None)
    | _ :: rest, _ -> walk ~limit ~keep { store with rows = rest }
  let area = function One n -> float_of_int n | Two { x; y } -> y *. float_of_int x | Three -> 0.
end
let () = [ 1; 2 ] |> List.map (fun x -> x * 2) |> List.iter (Printf.printf "%d\n")
