(ns shop.orders
  (:require [clojure.string :as str]))
(defrecord Point [x y])
(def limits {:low 1 :high 9.5 :names #{"a" "b"} :ratio 1/2})
(defn walk
  "Keeps the points inside the limits."
  ([points] (walk points 3))
  ([points limit]
   (let [a 0 b 1 {:keys [low high]} limits]
     (for [{:keys [x y] :as point} points
           :when (and (> x low) (or (< y high) (= x limit)))
           :let [z (if (pos? x) (* x 2) (- x))]]
       (cond (= z a) point
             (some-> y inc even?) (assoc point :y b)
             :else (update point :x #(+ % limit)))))))
(defmacro unless [test & body] `(if ~test nil (do ~@body)))
(->> [(->Point 1 2)] (map (fn [p] (:x p))) (filter odd?) (reduce + 0))
(try (str/join ", " ["a" \b]) (catch Exception e (throw e)) (finally nil))
